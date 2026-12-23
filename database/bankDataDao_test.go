package database

import (
	"context"
	"testing"

	"at.ourproject/vfeeg-backend/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// "Bankdaten übernehmen" against the database: platform community TE000451, communities TE000452–TE000456.
const (
	bdPlatform = "TE000451"
	bdIbanNew  = "AT483200000012345864"
)

var bdTenants = []string{bdPlatform, "TE000452", "TE000453", "TE000454", "TE000455", "TE000456"}

func bdId(n string) string { return "b4510000-0000-4000-8000-0000000000" + n }

func bdMeter(f *bulkFx, n, name string) {
	f.t.Helper()
	f.exec(`INSERT INTO base.meteringpoint (metering_point_id, participant_id, tenant, direction, status, flag, "equipmentName")
		VALUES ('AT0099990000000000000000000451'||$1::text, $2, $3, 'CONSUMPTION', 'ACTIVE', 1, $4)`, n, bdId(n), bdPlatform, name)
}

// bdBank reads IBAN, owner, bank name, direct debit type, mandate reference and mandate date of a member.
func bdBank(f *bulkFx, n string) map[string]*string {
	f.t.Helper()
	row := struct {
		Iban, Owner, Bank, Debit, Ref, Date *string
	}{}
	require.NoError(f.t, testDB.DbInstance.QueryRow(`SELECT iban, owner, "bankName", sepa_direct_debit, mandate_reference,
		mandate_date::text FROM base.bankaccount WHERE participant_id = $1`, bdId(n)).
		Scan(&row.Iban, &row.Owner, &row.Bank, &row.Debit, &row.Ref, &row.Date))
	return map[string]*string{"iban": row.Iban, "owner": row.Owner, "bank": row.Bank, "debit": row.Debit, "ref": row.Ref, "date": row.Date}
}

// bdScenario: 1 → TE000452 (direct debit, new IBAN), 2 → TE000453 (no IBAN), 3 → TE000454 (empty owner and bank),
// 4 → TE000455 by RC number, without a bank account row, 5 and 6 → both TE000456.
func bdScenario(t *testing.T) *bulkFx {
	f := newBulkFx(t, bdTenants...)
	for _, tenant := range bdTenants {
		f.eeg(tenant, nil)
	}
	f.exec(`UPDATE base.eeg SET iban = 'AT48 3200 0000 1234 5864', owner = 'EEG Zwei', "bankName" = 'Bank Zwei' WHERE tenant = 'TE000452'`)
	f.exec(`UPDATE base.eeg SET iban = NULL WHERE tenant = 'TE000453'`)
	f.exec(`UPDATE base.eeg SET iban = $1, owner = '', "bankName" = NULL WHERE tenant = 'TE000454'`, bdIbanNew)
	f.exec(`UPDATE base.eeg SET "rcNumber" = 'RC100455' WHERE tenant = 'TE000455'`)
	for _, n := range []string{"01", "02", "03", "05", "06"} {
		f.member(bulkFxMember{id: bdId(n), tenant: bdPlatform, number: n, debit: sp("CORE"), ref: sp("M-" + n)})
	}
	f.member(bulkFxMember{id: bdId("04"), tenant: bdPlatform, number: "04", noBank: true})
	f.exec(`UPDATE base.bankaccount SET owner = 'Alt', "bankName" = 'Altbank' WHERE participant_id = ANY(ARRAY[$1, $2]::uuid[])`,
		bdId("02"), bdId("03"))
	for n, name := range map[string]string{"01": " te000452", "02": "TE000453", "03": "TE000454", "04": "rc100455 ",
		"05": "TE000456", "06": "te000456"} {
		bdMeter(f, n, name)
	}
	return f
}

func bdItems(p *model.BankPlan) []*model.BankApplyItem {
	var items []*model.BankApplyItem
	for _, r := range p.Rows {
		if r.Class == model.BulkClassChanged {
			items = append(items, &model.BankApplyItem{ParticipantId: r.ParticipantId, ExpectedOld: r.OldValue, ExpectedNew: r.NewValue})
		}
	}
	return items
}

func bdPreview(f *bulkFx) *model.BankPlan {
	f.t.Helper()
	p, err := f.db.BankDataPreview(context.Background(), f.eegOf(bdPlatform))
	require.NoError(f.t, err)
	return p
}

func bdApply(f *bulkFx, items []*model.BankApplyItem) (*model.BankApplyResult, error) {
	f.t.Helper()
	req := &model.BankApplyRequest{Items: items}
	require.NoError(f.t, req.ValidateItems())
	return f.db.BankDataApply(context.Background(), f.eegOf(bdPlatform), "support-user", req)
}

// Preview writes nothing; apply writes IBAN (without blanks), owner and bank name, leaves direct debit type and
// mandate alone, creates a missing row without mandate date, and the next billing sees the new IBAN. A second run
// finds everything the same.
func TestBankData_previewAndApply(t *testing.T) {
	f := bdScenario(t)
	before := bdBank(f, "01")
	p := bdPreview(f)
	assert.Equal(t, model.BankCounts{Changed: 3, NoAccount: 1, NotMatchable: 2}, p.Counts)
	assert.Equal(t, before, bdBank(f, "01"), "the preview writes nothing")

	res, err := bdApply(f, bdItems(p))
	require.NoError(t, err)
	assert.Equal(t, 3, res.Changed)
	assert.Empty(t, res.Skipped)

	b := bdBank(f, "01")
	assert.Equal(t, bdIbanNew, *b["iban"])
	assert.Equal(t, "EEG Zwei", *b["owner"])
	assert.Equal(t, "Bank Zwei", *b["bank"])
	for _, k := range []string{"debit", "ref", "date"} {
		assert.Equal(t, before[k], b[k], "%s unchanged", k)
	}
	assert.Equal(t, "support-user", f.modifiedBy(bdId("01")))

	b = bdBank(f, "02")
	assert.Equal(t, "AT611904300234573201", *b["iban"], "community without IBAN: member unchanged")
	assert.Equal(t, "Alt", *b["owner"])
	assert.Equal(t, "test", f.modifiedBy(bdId("02")))

	b = bdBank(f, "03")
	assert.Equal(t, bdIbanNew, *b["iban"])
	assert.Equal(t, "Alt", *b["owner"], "an empty owner does not overwrite")
	assert.Equal(t, "Altbank", *b["bank"], "an empty bank name does not overwrite")

	b = bdBank(f, "04")
	assert.Equal(t, "AT611904300234573201", *b["iban"], "a new bank account row")
	assert.Nil(t, b["date"], "no mandate date from the column default")
	assert.Equal(t, "NONE", *b["debit"], "no direct debit, whatever the column default")

	for _, n := range []string{"05", "06"} {
		assert.Equal(t, "AT611904300234573201", *bdBank(f, n)["iban"])
		assert.Equal(t, "test", f.modifiedBy(bdId(n)), "duplicates stay unchanged")
	}

	var billed string
	require.NoError(t, testDB.DbInstance.Get(&billed,
		`SELECT participant_bank_iban FROM base.billing_masterdata WHERE participant_id = $1 LIMIT 1`, bdId("01")))
	assert.Equal(t, bdIbanNew, billed)

	again := bdPreview(f)
	assert.Equal(t, model.BankCounts{Unchanged: 3, NoAccount: 1, NotMatchable: 2}, again.Counts)
}

// A value changed between preview and apply (at the member or at the community) skips the row; the others are
// written.
func TestBankData_changedSincePreview(t *testing.T) {
	f := bdScenario(t)
	p := bdPreview(f)
	f.exec(`UPDATE base.bankaccount SET owner = 'Von Hand' WHERE participant_id = $1`, bdId("01"))
	f.exec(`UPDATE base.eeg SET "bankName" = 'Neue Bank' WHERE tenant = 'TE000455'`)

	res, err := bdApply(f, bdItems(p))
	require.NoError(t, err)
	assert.Equal(t, 1, res.Changed)
	assert.ElementsMatch(t, []*model.BulkSkip{{ParticipantId: bdId("01"), Reason: model.BulkSkipChanged},
		{ParticipantId: bdId("04"), Reason: model.BulkSkipChanged}}, res.Skipped)
	assert.Equal(t, "AT611904300234573201", *bdBank(f, "01")["iban"])
	assert.Equal(t, bdIbanNew, *bdBank(f, "03")["iban"])
	var n int
	require.NoError(t, testDB.DbInstance.Get(&n, `SELECT count(*) FROM base.bankaccount WHERE participant_id = $1`, bdId("04")))
	assert.Zero(t, n, "no row created for a skipped member")
}

// A member outside the platform community or unknown rejects the whole request (400), nothing is written.
func TestBankData_applyRejectsForeignIds(t *testing.T) {
	f := bdScenario(t)
	f.member(bulkFxMember{id: bdId("11"), tenant: "TE000452", number: "1"})
	items := bdItems(bdPreview(f))
	for name, id := range map[string]string{"foreign": bdId("11"), "unknown": bdId("99")} {
		t.Run(name, func(t *testing.T) {
			_, err := bdApply(f, append(append([]*model.BankApplyItem{}, items...),
				&model.BankApplyItem{ParticipantId: id, ExpectedOld: "o", ExpectedNew: "n"}))
			assert.Equal(t, 6102, vfCode(t, err))
			assert.Equal(t, "AT611904300234573201", *bdBank(f, "01")["iban"])
		})
	}
}

package model

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/guregu/null.v4"
)

const (
	bkIbanA = "AT611904300234573201"
	bkIbanB = "AT483200000012345864"
)

// bkCommunity has an IBAN, owner and bank name.
func bkCommunity(tenant, rc, iban string) *BankCommunity {
	return &BankCommunity{Tenant: tenant, Name: "EEG " + tenant, RcNumber: rc, Iban: null.StringFrom(iban),
		Owner: null.StringFrom("Inhaber " + tenant), BankName: null.StringFrom("Bank " + tenant)}
}

// bkMember has a bank account row with IBAN B, its own owner and bank, and no direct debit.
func bkMember(nr string) *BankMember {
	return &BankMember{Id: "p-" + nr, Number: null.StringFrom(nr), Firstname: "EEG", Lastname: nr,
		BankId: null.StringFrom("b-" + nr), Iban: null.StringFrom(bkIbanB), Owner: null.StringFrom("Alt"),
		BankName: null.StringFrom("Altbank"), DebitType: null.StringFrom("NONE")}
}

func bkMeter(nr, name string) *BankMeter {
	return &BankMeter{ParticipantId: "p-" + nr, Name: null.StringFrom(name)}
}

func bkSnap(members []*BankMember, meters []*BankMeter, communities ...*BankCommunity) *BankSnapshot {
	return &BankSnapshot{Platform: "RC000000", Members: members, Meters: meters,
		Communities: append(communities, bkCommunity("RC000000", "RC000000", bkIbanA))}
}

func bkRow(t *testing.T, p *BankPlan, nr string) *BankRow {
	t.Helper()
	for _, r := range p.Rows {
		if r.ParticipantNumber == nr {
			return r
		}
	}
	require.Failf(t, "no row", "member %s", nr)
	return nil
}

// Matching: blanks at the edge and case do not count; tenant before RC number; one hit only.
func TestPlanBankData_matching(t *testing.T) {
	communities := []*BankCommunity{
		bkCommunity("RC101294", "RC101294", bkIbanA),
		// GEA: two tenants under one RC number
		bkCommunity("GC101234-012", "GC101234", bkIbanA),
		bkCommunity("GC101234-013", "GC101234", bkIbanA),
		// tenant TE000777 vs. a community whose RC number is TE000777
		bkCommunity("TE000777", "RC100777", bkIbanA),
		bkCommunity("TE000778", "TE000777", bkIbanA),
	}
	members := []*BankMember{bkMember("1"), bkMember("2"), bkMember("3"), bkMember("4"), bkMember("5"),
		bkMember("6"), bkMember("7"), bkMember("8"), bkMember("9")}
	meters := []*BankMeter{
		bkMeter("1", "rc101294 "),
		bkMeter("2", " gc101234-012"),
		bkMeter("3", "GC101234"),
		bkMeter("4", "TE000777"),
		bkMeter("5", "Harald Beispiel"),
		{ParticipantId: "p-6"}, // no name
		// 7: no active metering point
		bkMeter("8", "RC000000"),
		bkMeter("9", ""), bkMeter("9", "GC101234-013"), // an unnamed one next to a named one
	}
	p := PlanBankData(bkSnap(members, meters, communities...), nil)
	require.Len(t, p.Rows, 9, "every member exactly once")

	want := map[string]struct{ tenant, reason string }{
		"1": {tenant: "RC101294"},
		"2": {tenant: "GC101234-012"},
		"3": {reason: bankReasonAmbiguous},
		"4": {tenant: "TE000777"},
		"5": {reason: bankReasonNoCommunity},
		"6": {reason: bankReasonNoName},
		"7": {reason: bankReasonNoMeter},
		"8": {reason: bankReasonPlatform},
		"9": {tenant: "GC101234-013"},
	}
	for nr, w := range want {
		r := bkRow(t, p, nr)
		if w.tenant != "" {
			require.NotNil(t, r.Community, nr)
			assert.Equal(t, w.tenant, r.Community.Tenant, nr)
			assert.Equal(t, BulkClassChanged, r.Class, nr)
		} else {
			assert.Nil(t, r.Community, nr)
			assert.Equal(t, bankClassNotMatchable, r.Class, nr)
			assert.Equal(t, w.reason, r.Reason, nr)
		}
	}
	assert.Equal(t, "rc101294", bkRow(t, p, "1").MeterName, "the name as stored, trimmed")
	assert.Equal(t, BankCounts{Changed: 4, NotMatchable: 5}, p.Counts)
}

// Two members for one community: both not matchable. Metering points naming different communities: not matchable.
func TestPlanBankData_duplicatesAndDifferentMeters(t *testing.T) {
	communities := []*BankCommunity{bkCommunity("RC100001", "RC100001", bkIbanA), bkCommunity("RC100002", "RC100002", bkIbanA)}
	meters := []*BankMeter{bkMeter("1", "RC100001"), bkMeter("2", "rc100001"),
		bkMeter("3", "RC100002"), bkMeter("3", "RC100003"),
		bkMeter("4", "RC100002"), bkMeter("4", " RC100002")}
	p := PlanBankData(bkSnap([]*BankMember{bkMember("1"), bkMember("2"), bkMember("3"), bkMember("4")}, meters, communities...), nil)
	assert.Equal(t, bankReasonDuplicate, bkRow(t, p, "1").Reason)
	assert.Equal(t, bankReasonDuplicate, bkRow(t, p, "2").Reason)
	assert.Equal(t, bankReasonMetersDiffer, bkRow(t, p, "3").Reason)
	assert.Equal(t, "RC100002", bkRow(t, p, "4").Community.Tenant, "two metering points with the same community")

	// two tenants that differ only in case: ambiguous, not the last one
	twins := []*BankCommunity{bkCommunity("TE000501", "RC100501", bkIbanA), bkCommunity("te000501", "RC100502", bkIbanA)}
	twinPlan := PlanBankData(bkSnap([]*BankMember{bkMember("5")}, []*BankMeter{bkMeter("5", "TE000501")}, twins...), nil)
	assert.Equal(t, bankReasonAmbiguous, twinPlan.Rows[0].Reason)
	assert.Equal(t, "RC100002, RC100002", bkRow(t, p, "4").MeterName)
}

// What is taken over: IBAN without blanks, owner and bank; empty owner/bank do not overwrite; a community without
// IBAN changes nothing; a second plan after taking over is all "schon gleich".
func TestPlanBankData_values(t *testing.T) {
	full := bkCommunity("RC100001", "RC100001", " AT61 1904 3002 3457 3201 ")
	noOwner := bkCommunity("RC100002", "RC100002", bkIbanA)
	noOwner.Owner, noOwner.BankName = null.StringFrom("  "), null.String{}
	noIban := bkCommunity("RC100003", "RC100003", " ")
	same := bkCommunity("RC100004", "RC100004", bkIbanB)
	noRow := bkMember("5")
	noRow.BankId, noRow.Iban, noRow.Owner, noRow.BankName, noRow.DebitType = null.String{}, null.String{}, null.String{}, null.String{}, null.String{}
	sameMember := bkMember("4")
	sameMember.Iban = null.StringFrom("AT48 3200 0000 1234 5864")
	sameMember.Owner, sameMember.BankName = same.Owner, same.BankName
	members := []*BankMember{bkMember("1"), bkMember("2"), bkMember("3"), sameMember, noRow}
	meters := []*BankMeter{bkMeter("1", "RC100001"), bkMeter("2", "RC100002"), bkMeter("3", "RC100003"),
		bkMeter("4", "RC100004"), bkMeter("5", "RC100001x")}
	full5 := bkCommunity("RC100001x", "RC100001x", bkIbanA)
	p := PlanBankData(bkSnap(members, meters, full, noOwner, noIban, same, full5), nil)

	r := bkRow(t, p, "1")
	assert.Equal(t, BulkClassChanged, r.Class)
	assert.Equal(t, bkIbanA, r.NewIban, "stored without blanks")
	assert.Equal(t, null.StringFrom("Inhaber RC100001"), r.NewOwner)
	assert.Equal(t, null.StringFrom("Bank RC100001"), r.NewBankName)
	assert.Equal(t, []string{bankFieldIban, bankFieldOwner, bankFieldBankName}, r.Fields)
	assert.Equal(t, "AT48 … 5864", r.OldText)
	assert.Equal(t, "AT61 … 3201", r.NewText)
	assert.Empty(t, r.Hints, "no direct debit")

	r = bkRow(t, p, "2")
	assert.Equal(t, null.StringFrom("Alt"), r.NewOwner, "an empty owner of the community does not overwrite")
	assert.Equal(t, null.StringFrom("Altbank"), r.NewBankName, "nor an empty bank name")
	assert.Equal(t, []string{bankFieldIban}, r.Fields)

	r = bkRow(t, p, "3")
	assert.Equal(t, bankClassNoAccount, r.Class)
	assert.Empty(t, r.OldValue+r.NewValue+r.NewText, "nothing to apply")

	assert.Equal(t, BulkClassUnchangedTarget, bkRow(t, p, "4").Class, "IBAN compared without blanks")

	r = bkRow(t, p, "5")
	assert.Equal(t, BulkClassChanged, r.Class, "a member without bank data gets them")
	assert.Equal(t, "", r.BankId)
	assert.Equal(t, "", r.OldText)
	assert.Equal(t, BankCounts{Changed: 3, Unchanged: 1, NoAccount: 1}, p.Counts)

	// after taking over: the members carry what was written
	for _, m := range members {
		if row := bkRow(t, p, m.Number.String); row.Class == BulkClassChanged {
			m.BankId, m.Iban, m.Owner, m.BankName = null.StringFrom("b"), null.StringFrom(row.NewIban), row.NewOwner, row.NewBankName
		}
	}
	again := PlanBankData(bkSnap(members, meters, full, noOwner, noIban, same, full5), nil)
	assert.Equal(t, BankCounts{Unchanged: 4, NoAccount: 1}, again.Counts, "a second run: all the same")
}

// The direct debit hint: CORE or B2B and a new IBAN; not for an owner change only, not for NONE.
func TestPlanBankData_directDebitHint(t *testing.T) {
	c1 := bkCommunity("RC100001", "RC100001", bkIbanA)
	c2 := bkCommunity("RC100002", "RC100002", bkIbanB)
	m1, m2, m3 := bkMember("1"), bkMember("2"), bkMember("3")
	m1.DebitType, m2.DebitType = null.StringFrom(" core "), null.StringFrom("B2B")
	c3 := bkCommunity("RC100003", "RC100003", bkIbanA)
	m3.DebitType = null.StringFrom("CORE")
	m3.Iban = null.StringFrom(bkIbanA)
	p := PlanBankData(bkSnap([]*BankMember{m1, m2, m3},
		[]*BankMeter{bkMeter("1", "RC100001"), bkMeter("2", "RC100002"), bkMeter("3", "RC100003")}, c1, c2, c3), nil)
	assert.Equal(t, []string{bankHintDirectDebit}, bkRow(t, p, "1").Hints)
	assert.Empty(t, bkRow(t, p, "2").Hints, "same IBAN, other owner")
	assert.Equal(t, []string{bankFieldOwner, bankFieldBankName}, bkRow(t, p, "2").Fields)
	assert.Empty(t, bkRow(t, p, "3").Hints)
}

// The fingerprints change with every value of the member or the community; the preview never carries an IBAN.
func TestPlanBankData_fingerprintsAndKeep(t *testing.T) {
	c := bkCommunity("RC100001", "RC100001", bkIbanA)
	plan := func(m *BankMember, c *BankCommunity, keep func(*BankRow) bool) *BankPlan {
		return PlanBankData(bkSnap([]*BankMember{m}, []*BankMeter{bkMeter("1", "RC100001")}, c), keep)
	}
	base := plan(bkMember("1"), c, nil).Rows[0]
	for name, mod := range map[string]func(m *BankMember, c *BankCommunity){
		"member owner":     func(m *BankMember, _ *BankCommunity) { m.Owner = null.StringFrom("Neu") },
		"member debit":     func(m *BankMember, _ *BankCommunity) { m.DebitType = null.StringFrom("CORE") },
		"member iban":      func(m *BankMember, _ *BankCommunity) { m.Iban = null.StringFrom("AT00") },
		"community owner":  func(_ *BankMember, c *BankCommunity) { c.Owner = null.StringFrom("Neu") },
		"community bank":   func(_ *BankMember, c *BankCommunity) { c.BankName = null.StringFrom("Neu") },
		"community iban":   func(_ *BankMember, c *BankCommunity) { c.Iban = null.StringFrom("DE89370400440532013000") },
		"bank row created": func(m *BankMember, _ *BankCommunity) { m.BankId = null.String{} },
	} {
		m, cc := bkMember("1"), *c
		mod(m, &cc)
		r := plan(m, &cc, nil).Rows[0]
		assert.False(t, r.OldValue == base.OldValue && r.NewValue == base.NewValue, name)
	}
	assert.Len(t, base.OldValue, 64)

	skipped := plan(bkMember("1"), c, func(*BankRow) bool { return false })
	assert.Equal(t, BulkClassSkipped, skipped.Rows[0].Class)
	assert.Equal(t, BankCounts{}, skipped.Counts, "a skipped row is not counted")
}

// The IBAN is compared and stored upper-cased; a community IBAN failing the check is never copied.
func TestPlanBankData_ibanCaseAndCheck(t *testing.T) {
	lower := bkCommunity("RC100001", "RC100001", "at61 1904 3002 3457 3201")
	invalid := bkCommunity("RC100002", "RC100002", "AT611904300234573202")
	same := bkCommunity("RC100003", "RC100003", bkIbanB)
	m3 := bkMember("3")
	m3.Iban, m3.Owner, m3.BankName = null.StringFrom("at48 3200 0000 1234 5864"), same.Owner, same.BankName
	p := PlanBankData(bkSnap([]*BankMember{bkMember("1"), bkMember("2"), m3},
		[]*BankMeter{bkMeter("1", "RC100001"), bkMeter("2", "RC100002"), bkMeter("3", "RC100003")}, lower, invalid, same), nil)
	assert.Equal(t, bkIbanA, bkRow(t, p, "1").NewIban)
	r := bkRow(t, p, "2")
	assert.Equal(t, bankClassNoAccount, r.Class)
	assert.Equal(t, bankReasonInvalidIban, r.Reason)
	assert.Empty(t, r.NewIban+r.NewText+r.NewValue, "never copied")
	assert.Equal(t, BulkClassUnchangedTarget, bkRow(t, p, "3").Class, "case does not count")
}

// Owner and bank name are compared and stored trimmed.
func TestPlanBankData_trimsOwnerAndBank(t *testing.T) {
	c := bkCommunity("RC100001", "RC100001", bkIbanA)
	c.Owner, c.BankName = null.StringFrom("  Inhaber RC100001 "), null.StringFrom(" Bank RC100001")
	same := bkMember("1")
	same.Iban, same.Owner, same.BankName = null.StringFrom(bkIbanA), null.StringFrom("Inhaber RC100001 "), null.StringFrom("Bank RC100001")
	p := PlanBankData(bkSnap([]*BankMember{same}, []*BankMeter{bkMeter("1", "RC100001")}, c), nil)
	assert.Equal(t, BulkClassUnchangedTarget, p.Rows[0].Class)

	other := bkMember("1")
	p = PlanBankData(bkSnap([]*BankMember{other}, []*BankMeter{bkMeter("1", "RC100001")}, c), nil)
	assert.Equal(t, null.StringFrom("Inhaber RC100001"), p.Rows[0].NewOwner)
	assert.Equal(t, null.StringFrom("Bank RC100001"), p.Rows[0].NewBankName)
}

func TestValidIban(t *testing.T) {
	for _, ok := range []string{bkIbanA, bkIbanB, "DE89370400440532013000", "GB82WEST12345698765432"} {
		assert.True(t, validIban(ok), ok)
	}
	for _, bad := range []string{"", "AT611904300234573202", "AT61190430023457320", "1T611904300234573201", "ATX11904300234573201",
		"AT61190430023457320!", "at611904300234573201"} {
		assert.False(t, validIban(bad), bad)
	}
}

func TestMaskIban(t *testing.T) {
	assert.Equal(t, "AT61 … 3201", maskIban("AT61 1904 3002 3457 3201"))
	assert.Equal(t, "", maskIban("  "))
	assert.Equal(t, "…", maskIban("AT611904"))
	assert.False(t, strings.Contains(maskIban(bkIbanA), "19043002"))
}

func TestBankApplyRequestValidateItems(t *testing.T) {
	const pid = "d4410000-0000-4000-8000-000000000001"
	item := func(id, old, new string) *BankApplyItem {
		return &BankApplyItem{ParticipantId: id, ExpectedOld: old, ExpectedNew: new}
	}
	ok := BankApplyRequest{Items: []*BankApplyItem{item(strings.ToUpper(pid), "o", "n")}}
	require.NoError(t, ok.ValidateItems())
	assert.Equal(t, pid, ok.Items[0].ParticipantId, "lower-cased")
	for name, c := range map[string]struct {
		req  BankApplyRequest
		code int
	}{
		"no items":     {BankApplyRequest{}, 6100},
		"null item":    {BankApplyRequest{Items: []*BankApplyItem{nil}}, 6100},
		"bad id":       {BankApplyRequest{Items: []*BankApplyItem{item("x", "o", "n")}}, 6100},
		"no old value": {BankApplyRequest{Items: []*BankApplyItem{item(pid, "", "n")}}, 6100},
		"no new value": {BankApplyRequest{Items: []*BankApplyItem{item(pid, "o", "")}}, 6100},
		"duplicate":    {BankApplyRequest{Items: []*BankApplyItem{item(pid, "o", "n"), item(strings.ToUpper(pid), "o", "n")}}, 6101},
	} {
		err := c.req.ValidateItems()
		var ve *VfeegError
		require.ErrorAs(t, err, &ve, name)
		assert.Equal(t, c.code, ve.Code, name)
		assert.NotContains(t, err.Error(), "Regel", "%s: no bulk-change wording", name)
		assert.NotContains(t, err.Error(), "Treffer", "%s: no bulk-change wording", name)
	}
}

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"at.ourproject/vfeeg-backend/api/middleware"
	"at.ourproject/vfeeg-backend/database"
	"at.ourproject/vfeeg-backend/model"
	"github.com/lib/pq"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Contract of /bulkchange/bankdata/* with eegfaktura-admin (fixtures testdata/bulkchange/bankdata.*.json):
// platform community RC000000, communities TE000446–TE000448.
const (
	bdPlatform = "RC000000"
	bdIbanOld  = "AT611904300234573201"
	bdIbanNew  = "AT483200000012345864"
)

func bdId(n string) string { return "d4450000-0000-4000-8000-0000000000" + n }

// bdSetup: 01 → TE000446 (new IBAN, owner and bank, direct debit), 02 → TE000447 (no IBAN), 03 named after a
// person, 04 → TE000448 (already the same).
func bdSetup(t *testing.T) {
	t.Helper()
	tenants := []string{bdPlatform, "TE000446", "TE000447", "TE000448"}
	clean := func() {
		bcExec(t, `DELETE FROM base.participant WHERE tenant = ANY($1)`, pq.Array(tenants))
		bcExec(t, `DELETE FROM base.eeg WHERE tenant = ANY($1)`, pq.Array(tenants))
	}
	clean()
	t.Cleanup(clean)
	for _, e := range []struct {
		tenant, name      string
		iban, owner, bank interface{}
	}{
		{bdPlatform, "VFEEG Test", bdIbanOld, "Verein", "Vereinsbank"},
		{"TE000446", "EEG Sechs", "AT48 3200 0000 1234 5864", "Inhaberin Sechs", "Bank Sechs"},
		{"TE000447", "EEG Sieben", nil, "Inhaberin Sieben", nil},
		{"TE000448", "EEG Acht", bdIbanNew, "Inhaberin Acht", "Bank Acht"},
	} {
		bcExec(t, `INSERT INTO base.eeg (tenant, name, "rcNumber", area, gridoperator_code, gridoperator_name, "communityId",
			street, "streetNumber", city, zip, email, iban, owner, "bankName") VALUES ($1::text, $2, CASE WHEN $1::text = 'RC000000'
			THEN 'RC000000' ELSE 'RC1'||substr($1::text, 4) END,
			'LOCAL', 'AT009999', 'Op', 'AT00999900000TC'||$1::text, 'Weg', '1', 'Linz', '4020', 'x@example.org', $3, $4, $5)`,
			e.tenant, e.name, e.iban, e.owner, e.bank)
	}
	for _, m := range []struct {
		n, name, meter, iban, owner, bank string
	}{
		{"01", "EEG Sechs", "TE000446", bdIbanOld, "Inhaber Alt", "Bank Alt"},
		{"02", "EEG Sieben", "TE000447", bdIbanOld, "Inhaber Alt", "Bank Alt"},
		{"03", "Harald Beispiel", "Harald Beispiel", bdIbanOld, "Inhaber Alt", "Bank Alt"},
		{"04", "EEG Acht", "te000448 ", bdIbanNew, "Inhaberin Acht", "Bank Acht"},
	} {
		bcExec(t, `INSERT INTO base.participant (id, tenant, "participantNumber", firstname, lastname, status, "createdBy",
			"lastModifiedBy") VALUES ($1, $2, $3, $4, '', 'ACTIVE', 'test', 'test')`, bdId(m.n), bdPlatform, m.n, m.name)
		bcExec(t, `INSERT INTO base.bankaccount (participant_id, iban, owner, "bankName", mandate_reference, mandate_date,
			sepa_direct_debit) VALUES ($1, $2, $3, $4, 'M-1', '2025-01-01', 'CORE')`, bdId(m.n), m.iban, m.owner, m.bank)
		bcExec(t, `INSERT INTO base.meteringpoint (metering_point_id, participant_id, tenant, status, flag, "equipmentName")
			VALUES ('AT00999900000000000000000445'||$1::text, $2, $3, 'ACTIVE', 1, $4)`, m.n, bdId(m.n), bdPlatform, m.meter)
	}
}

// Without superuser both routes answer 403 (also with the admin group), an invalid token 401; an unknown
// community 404.
func TestBankData_authAndTenant(t *testing.T) {
	bdSetup(t)
	cases := []struct {
		name, path, token, tenant string
		want                      int
	}{
		{"no token: preview", "/bulkchange/bankdata/preview", "", bdPlatform, http.StatusForbidden},
		{"admin group: preview", "/bulkchange/bankdata/preview", "admin", bdPlatform, http.StatusForbidden},
		{"admin group: apply", "/bulkchange/bankdata/apply", "admin", bdPlatform, http.StatusForbidden},
		{"no token: apply", "/bulkchange/bankdata/apply", "", bdPlatform, http.StatusForbidden},
		{"invalid token: apply", "/bulkchange/bankdata/apply", "bad", bdPlatform, http.StatusUnauthorized},
		{"superuser, other community", "/bulkchange/bankdata/preview", "superuser", "TE000446", http.StatusBadRequest},
		{"superuser, other community: apply", "/bulkchange/bankdata/apply", "superuser", "TE000446", http.StatusBadRequest},
		{"superuser, no tenant", "/bulkchange/bankdata/preview", "superuser", "", http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := bcServe(t, http.MethodPost, c.path, c.token, c.tenant, bcFixture(t, "bankdata.apply.request.json"))
			assert.Equal(t, c.want, w.Code, w.Body.String())
		})
	}
	var iban string
	require.NoError(t, testDB.DbInstance.Get(&iban, `SELECT iban FROM base.bankaccount WHERE participant_id = $1`, bdId("01")))
	assert.Equal(t, bdIbanOld, iban, "nothing written")
}

// Preview and apply as in the fixtures; no answer and no log line carries an IBAN, an owner or a bank name.
func TestBankDataContract_previewAndApply(t *testing.T) {
	bdSetup(t)
	prev := logrus.StandardLogger().ReplaceHooks(make(logrus.LevelHooks))
	t.Cleanup(func() { logrus.StandardLogger().ReplaceHooks(prev) })
	hook := logrustest.NewLocal(logrus.StandardLogger())
	secrets := []string{bdIbanOld, bdIbanNew, "3200 0000", "Inhaber", "Bank Sechs", "Bank Alt", "Bank Acht"}

	w := bcServe(t, http.MethodPost, "/bulkchange/bankdata/preview", "superuser", strings.ToLower(bdPlatform), "")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, bcFixture(t, "bankdata.preview.response.json"), w.Body.String())
	answers := w.Body.String()

	w = bcServe(t, http.MethodPost, "/bulkchange/bankdata/apply", "superuser", bdPlatform, bcFixture(t, "bankdata.apply.request.json"))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.JSONEq(t, bcFixture(t, "bankdata.apply.response.json"), w.Body.String())
	answers += w.Body.String()

	for _, e := range hook.AllEntries() {
		line, err := e.String()
		require.NoError(t, err)
		answers += line
	}
	for _, s := range secrets {
		assert.NotContains(t, answers, s)
	}

	var got struct {
		Iban, Owner, Bank, Debit, Ref, By string
	}
	require.NoError(t, testDB.DbInstance.QueryRow(`SELECT b.iban, b.owner, b."bankName", b.sepa_direct_debit,
		b.mandate_reference, p."lastModifiedBy" FROM base.bankaccount b JOIN base.participant p ON p.id = b.participant_id
		WHERE p.id = $1`, bdId("01")).Scan(&got.Iban, &got.Owner, &got.Bank, &got.Debit, &got.Ref, &got.By))
	assert.Equal(t, struct{ Iban, Owner, Bank, Debit, Ref, By string }{bdIbanNew, "Inhaberin Sechs", "Bank Sechs", "CORE",
		"M-1", "support-user"}, got)
}

// An apply body outside the contract is 400 (6100/6101/6102), a token without user name 403 (6106).
func TestBankData_badApplyRequests(t *testing.T) {
	bdSetup(t)
	const foreign = "d4460000-0000-4000-8000-000000000001"
	bcExec(t, `INSERT INTO base.participant (id, tenant, firstname, "createdBy", "lastModifiedBy")
		VALUES ($1, 'TE000446', 'Fremd', 'test', 'test')`, foreign)
	item := func(id string) string {
		return `{"participantId": "` + id + `", "expectedOld": "o", "expectedNew": "n"}`
	}
	cases := map[string]struct {
		body string
		code int
	}{
		"no items":       {`{"items": []}`, 6100},
		"unknown key":    {`{"items": [` + item(bdId("01")) + `], "iban": "AT1"}`, 6100},
		"no fingerprint": {`{"items": [{"participantId": "` + bdId("01") + `"}]}`, 6100},
		"duplicate":      {`{"items": [` + item(bdId("01")) + `, ` + item(strings.ToUpper(bdId("01"))) + `]}`, 6101},
		"unknown id":     {`{"items": [` + item(bdId("99")) + `]}`, 6102},
		"foreign id":     {`{"items": [` + item(foreign) + `]}`, 6102},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := bcServe(t, http.MethodPost, "/bulkchange/bankdata/apply", "superuser", bdPlatform, c.body)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Equal(t, c.code, bcCode(t, w.Body))
		})
	}
	w := bcServe(t, http.MethodPost, "/bulkchange/bankdata/apply", "superuser-no-name", bdPlatform,
		bcFixture(t, "bankdata.apply.request.json"))
	require.Equal(t, http.StatusForbidden, w.Code)
	assert.Equal(t, 6106, bcCode(t, w.Body))
	w = bcServe(t, http.MethodGet, "/bulkchange/bankdata/preview", "superuser", bdPlatform, "")
	assert.Equal(t, http.StatusNotFound, w.Code, "the preview is POST only")
}

type bankDataFails struct {
	database.Database
	err error
}

func (b bankDataFails) BulkEeg(context.Context, string) (*model.BulkEeg, error) {
	return &model.BulkEeg{Tenant: bdPlatform}, nil
}

func (b bankDataFails) BankDataApply(context.Context, *model.BulkEeg, string, *model.BankApplyRequest) (*model.BankApplyResult, error) {
	return nil, b.err
}

// R1-8: the errors of this page name neither the bulk change nor rules, tariffs or creditor ids.
func TestBankData_neutralErrorTexts(t *testing.T) {
	for _, c := range []struct {
		err    error
		status int
	}{
		{model.ErrBulkChange(errors.New("pq: connection reset")), http.StatusInternalServerError},
		{model.ErrBulkOutcomeUnknown(errors.New("pq: commit")), http.StatusInternalServerError},
		{model.ErrBulkLocked(errors.New("Für diese Gemeinschaft oder Gläubiger-ID läuft gerade eine Massenänderung")), http.StatusConflict},
		{model.ErrBulkTooLarge(errors.New("Bitte die Regel enger fassen")), http.StatusRequestEntityTooLarge},
	} {
		h := &BulkChangeHandler{db: bankDataFails{err: c.err}}
		req := httptest.NewRequest(http.MethodPost, "/bulkchange/bankdata/apply", strings.NewReader(bcFixture(t, "bankdata.apply.request.json")))
		w := httptest.NewRecorder()
		h.bankDataApply()(w, req, &middleware.PlatformClaims{Username: "support-user"}, bdPlatform)
		require.Equal(t, c.status, w.Code)
		for _, word := range []string{"Massenänderung", "Regel", "Tarif", "Gläubiger", "pq:"} {
			assert.NotContains(t, w.Body.String(), word)
		}
	}
}

// Only the platform community RC000000 (any case) is accepted; another community is 400 with a clear text, and the
// platform community itself must exist (404 otherwise).
func TestBankData_platformOnly(t *testing.T) {
	bdSetup(t)
	for _, tenant := range []string{"TE000446", "GC101234-012", "RC0000001"} {
		w := bcServe(t, http.MethodPost, "/bulkchange/bankdata/preview", "superuser", tenant, "")
		require.Equal(t, http.StatusBadRequest, w.Code, tenant)
		assert.Equal(t, 6100, bcCode(t, w.Body))
		assert.Contains(t, w.Body.String(), "nur für die Plattform-Gemeinschaft RC000000")
		w = bcServe(t, http.MethodPost, "/bulkchange/bankdata/apply", "superuser", tenant, bcFixture(t, "bankdata.apply.request.json"))
		require.Equal(t, http.StatusBadRequest, w.Code, tenant)
	}
	w := bcServe(t, http.MethodPost, "/bulkchange/bankdata/preview", "superuser", "rc000000", "")
	assert.Equal(t, http.StatusOK, w.Code, "case-insensitive")

	bcExec(t, `DELETE FROM base.participant WHERE tenant = 'RC000000'`)
	bcExec(t, `DELETE FROM base.eeg WHERE tenant = 'RC000000'`)
	w = bcServe(t, http.MethodPost, "/bulkchange/bankdata/preview", "superuser", bdPlatform, "")
	assert.Equal(t, http.StatusNotFound, w.Code, "the platform community is not there")
}

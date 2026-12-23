package model

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"unicode"

	"gopkg.in/guregu/null.v4"
)

// Bank data of the communities into the platform community (konzept-bankdaten-plattform-gemeinschaft.md): every
// member of the platform community (VFEEG, RC000000) is a community; the name of its active metering point names
// it. Preview and apply like the bulk change: the same planner on a snapshot, apply plans again on the locked state.
// IBAN, owner and bank name never leave the backend in clear text: the preview shows the IBAN shortened, apply
// compares fingerprints.

// BankPlatformTenant is the only community the page works on: the platform community VFEEG (compared
// case-insensitively with the header tenant).
const BankPlatformTenant = "RC000000"

// Classes of a member (UNCHANGED_TARGET as in the bulk change: "schon gleich").
const (
	bankClassNoAccount    = "NO_ACCOUNT"
	bankClassNotMatchable = "NOT_MATCHABLE"
)

// Reasons of NOT_MATCHABLE.
const (
	bankReasonNoMeter      = "NO_METER"      // no active metering point
	bankReasonNoName       = "NO_NAME"       // the active metering points have no name
	bankReasonNoCommunity  = "NO_COMMUNITY"  // no community with this tenant or RC number
	bankReasonAmbiguous    = "AMBIGUOUS"     // no tenant, but several communities with this RC number
	bankReasonDuplicate    = "DUPLICATE"     // the community is matched by another member too
	bankReasonMetersDiffer = "METERS_DIFFER" // the active metering points name different communities
	bankReasonPlatform     = "PLATFORM"      // the platform community itself
	// bankReasonInvalidIban: NO_ACCOUNT, the IBAN of the community fails the check (never copied)
	bankReasonInvalidIban = "INVALID_IBAN"
)

// bankHintDirectDebit: the member pays by direct debit (CORE/B2B) and its IBAN changes (a mandate change).
const bankHintDirectDebit = "DIRECT_DEBIT"

// Fields of the bank data that change.
const (
	bankFieldIban     = "IBAN"
	bankFieldOwner    = "OWNER"
	bankFieldBankName = "BANK_NAME"
)

// BankMember is a member of the platform community with its bank account row (BankId invalid: no row).
type BankMember struct {
	Id        string      `db:"id"`
	Number    null.String `db:"participant_number"`
	Firstname string      `db:"firstname"`
	Lastname  string      `db:"lastname"`
	BankId    null.String `db:"bank_id"`
	Iban      null.String `db:"iban"`
	Owner     null.String `db:"owner"`
	BankName  null.String `db:"bank_name"`
	DebitType null.String `db:"sepa_direct_debit"`
}

// BankMeter is the name of an active metering point of a member.
type BankMeter struct {
	ParticipantId string      `db:"participant_id"`
	Name          null.String `db:"name"`
}

// BankCommunity is a community with the bank data of its settings.
type BankCommunity struct {
	Tenant   string      `db:"tenant"`
	Name     string      `db:"name"`
	RcNumber string      `db:"rcNumber"`
	Iban     null.String `db:"iban"`
	Owner    null.String `db:"owner"`
	BankName null.String `db:"bank_name"`
}

// BankSnapshot is what the planner sees: the platform community's members and meters, all communities.
type BankSnapshot struct {
	Platform    string
	Members     []*BankMember
	Meters      []*BankMeter
	Communities []*BankCommunity
}

// BankRow is one member of the platform community in the plan.
type BankRow struct {
	ParticipantId     string         `json:"participantId"`
	ParticipantNumber string         `json:"participantNumber"`
	Name              string         `json:"name"`
	MeterName         string         `json:"meterName"`
	Community         *BulkCommunity `json:"community"`
	// OldText/NewText: the IBAN shortened to its first and last four characters.
	OldText string `json:"oldText"`
	NewText string `json:"newText"`
	// OldValue/NewValue: fingerprints of the member's bank data and of the data to write (CHANGED and
	// UNCHANGED_TARGET only); admin sends them back as expectedOld/expectedNew.
	OldValue string   `json:"oldValue"`
	NewValue string   `json:"newValue"`
	Fields   []string `json:"fields"`
	Class    string   `json:"class"`
	Reason   string   `json:"reason,omitempty"`
	Hints    []string `json:"hints"`

	// what the DAO writes (CHANGED only)
	BankId      string      `json:"-"`
	NewIban     string      `json:"-"`
	NewOwner    null.String `json:"-"`
	NewBankName null.String `json:"-"`
}

// BankCounts are the counters of the preview.
type BankCounts struct {
	Changed      int `json:"changed"`
	Unchanged    int `json:"unchanged"`
	NoAccount    int `json:"noAccount"`
	NotMatchable int `json:"notMatchable"`
}

// BankPlan is the answer of the preview and the base of apply.
type BankPlan struct {
	Counts BankCounts `json:"counts"`
	Rows   []*BankRow `json:"rows"`
}

// BankApplyItem is one CHANGED row of the preview, sent back to apply.
type BankApplyItem struct {
	ParticipantId string `json:"participantId"`
	ExpectedOld   string `json:"expectedOld"`
	ExpectedNew   string `json:"expectedNew"`
}

// BankApplyRequest is the body of POST /bulkchange/bankdata/apply.
type BankApplyRequest struct {
	Items []*BankApplyItem `json:"items"`
}

// BankApplyResult is the answer of apply: the written rows, the skipped ones with the reason.
type BankApplyResult struct {
	Changed int         `json:"changed"`
	Skipped []*BulkSkip `json:"skipped"`
	Rows    []*BankRow  `json:"rows"`
}

// ValidateItems checks the rows of an apply request: at least one, ids well-formed (lower-cased), fingerprints
// given, no row twice (ErrBulkDuplicateItem). Whether the ids belong to the community is checked in the database.
func (r *BankApplyRequest) ValidateItems() error {
	if len(r.Items) == 0 {
		return errBankRequest("keine Zeilen zum Übernehmen")
	}
	seen := make(map[string]bool, len(r.Items))
	for _, it := range r.Items {
		if it == nil || it.ExpectedOld == "" || it.ExpectedNew == "" {
			return errBankRequest("Zeile ohne Prüfwerte")
		}
		id, err := normParticipantId(it.ParticipantId)
		if err != nil {
			return errBankRequest("participantId ungültig")
		}
		it.ParticipantId = id
		if seen[id] {
			return ErrBulkDuplicateItem(errors.New("Eine Zeile ist doppelt in der Anfrage."))
		}
		seen[id] = true
	}
	return nil
}

// errBankRequest: an invalid apply request of the bank data page (code of ErrBulkRule, without the bulk change's
// "Regel ungültig").
func errBankRequest(text string) error { return ErrBulkRule(errors.New("Anfrage ungültig: " + text)) }

// bankKey normalises a metering point name, tenant or RC number for the matching: trimmed, case-insensitive.
func bankKey(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// compactIban is the IBAN without any blanks and upper-cased, as compared and stored.
func compactIban(s string) string {
	return strings.ToUpper(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, s))
}

// validIban checks a compact IBAN: two letters, two check digits, then letters or digits, 15–34 characters in all,
// and the ISO 13616 check (mod 97).
func validIban(s string) bool {
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	isUpper := func(c byte) bool { return c >= 'A' && c <= 'Z' }
	if len(s) < 15 || len(s) > 34 || !isUpper(s[0]) || !isUpper(s[1]) || !isDigit(s[2]) || !isDigit(s[3]) {
		return false
	}
	rem := 0
	for _, c := range []byte(s[4:] + s[:4]) {
		switch {
		case isDigit(c):
			rem = (rem*10 + int(c-'0')) % 97
		case isUpper(c):
			rem = (rem*100 + int(c-'A') + 10) % 97
		default:
			return false
		}
	}
	return rem == 1
}

// maskIban shortens an IBAN to its first and last four characters ("" stays "").
func maskIban(iban string) string {
	s := []rune(compactIban(iban))
	if len(s) == 0 {
		return ""
	}
	if len(s) <= 8 {
		return "…"
	}
	return string(s[:4]) + " … " + string(s[len(s)-4:])
}

// fingerprint hashes values so that apply can tell a change without the values passing through the browser.
func fingerprint(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// oldFingerprint covers the member's bank data as stored, its direct debit type (the preview's warning depends on
// it), and whether it has a bank account row at all.
func oldFingerprint(m *BankMember) string {
	row := "no-row"
	if m.BankId.Valid {
		row = "row"
	}
	return fingerprint("old", row, m.Iban.String, m.Owner.String, m.BankName.String, m.DebitType.String)
}

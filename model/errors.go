package model

import (
	"errors"
	"fmt"
)

type VfeegError struct {
	Code int
	Err  error
}

func (r *VfeegError) Error() string {
	return r.Err.Error()
}

// Unwrap gives errors.Is and errors.As the wrapped error. errors.As(err, &ve) still finds the outermost VfeegError.
func (r *VfeegError) Unwrap() error {
	return r.Err
}

func Wrap(err error, code int) *VfeegError {
	return &VfeegError{
		Code: code,
		Err:  err,
	}
}

func PartialWrap(code int) func(err error) *VfeegError {
	return func(err error) *VfeegError {
		return &VfeegError{
			Code: code,
			Err:  err,
		}
	}
}

// HasCode tells whether the outermost VfeegError of err has the code (a VfeegError wrapped in another one is not
// looked at).
func HasCode(err error, code int) bool {
	var ve *VfeegError
	return errors.As(err, &ve) && ve.Code == code
}

// Codes that handlers compare or answer without a VfeegError.
const (
	// Settlement interval change (api/settlementInterval.go): invalid request (400), the interval is already set
	// (400), refused by the billing state (409), database failure (500).
	CodeSettlementIntervalInvalid   = 1060
	CodeSettlementIntervalUnchanged = 1061
	CodeSettlementIntervalRefused   = 1062
	CodeSettlementIntervalFailed    = 1063

	// The community (base.eeg) of the tenant does not exist.
	CodeEegNotFound = 1001

	CodeTariffLocked = 4003

	CodeBulkRule           = 6100
	CodeBulkDuplicateItem  = 6101
	CodeBulkStalePreview   = 6102
	CodeBulkUnknownTenant  = 6103
	CodeBulkLocked         = 6104
	CodeBulkChange         = 6105
	CodeBulkNoUser         = 6106
	CodeBulkTooLarge       = 6107
	CodeBulkOutcomeUnknown = 6108
)

var ErrParseJson = PartialWrap(2000)

var ErrOpenTx = PartialWrap(998)

var ErrGetEeg = PartialWrap(1000)

var ErrGetParticipant = PartialWrap(1100)
var ErrCompleteParticipant = PartialWrap(1101)
var ErrUpdateParticipant = PartialWrap(1102)
var ErrInsertParticipant = PartialWrap(1103)
var ErrRegisterParticipant = PartialWrap(1104)
var ErrFindParticipant = PartialWrap(1106)
var ErrDeleteParticipant = PartialWrap(1107)

// Anfrage ohne Mandant. Ein fremder Teilnehmer bekommt dieselbe Antwort wie ein unbekannter
// (ErrFindParticipant, "participant not found"); getrennt werden die beiden nur im Log.
var ErrForeignTenantParticipant = PartialWrap(1108)

// A metering point of the member was active or is on its way there: the delete would take its history along.
var ErrParticipantHasActivatedMeter = PartialWrap(1109)

var ErrRemoveMeteringPoint = PartialWrap(1201)
var ErrStatusMeter = PartialWrap(1202)
var ErrSaveMeteringPoint = PartialWrap(1203)
var ErrUnknownActivationMode = PartialWrap(1204)

// activationMode OFFLINE (ANFORDERUNG_ECOF with activation code): the grid operators no longer
// support it (decision 2026-10-30). Rejected before anything is written or sent.
var ErrOfflineRegistrationUnsupported = PartialWrap(1205)

// The metering point is already stored at this member (e.g. inactive after a revoke): it is registered again
// through the process "Zählpunkt aktivieren", not added a second time (platform#247). Answered with 409.
var ErrMeterExistsAtParticipant = PartialWrap(1206)

// MeterExistsAtParticipantText is the German text of ErrMeterExistsAtParticipant for the user: the meter is
// assigned to the member (shown in its list).
const MeterExistsAtParticipantText = "Dieser Zählpunkt ist bei diesem Mitglied schon vorhanden. Einen inaktiven Zählpunkt " +
	"meldest du unter Prozesse → Zählpunkt aktivieren wieder an."

// MeterHiddenAtParticipantText: the member still has a moved or archived row of the meter, hidden from its list,
// which the process cannot reach either.
const MeterHiddenAtParticipantText = "Dieser Zählpunkt war bei diesem Mitglied schon einmal angelegt (verschoben oder " +
	"archiviert) und kann hier nicht neu angelegt werden. Bitte wende dich an den Support."

// The metering point is active (or being registered) at another member of the community: the partial unique index
// idx_unique_meteringpoint_active allows one assigned row per metering point and tenant.
var ErrMeterActiveAtOtherParticipant = PartialWrap(1207)

// MeterActiveAtOtherParticipantText is the German text of ErrMeterActiveAtOtherParticipant; %s is the metering point.
const MeterActiveAtOtherParticipantText = "Der Zählpunkt %s ist schon einem anderen Mitglied dieser Gemeinschaft " +
	"zugeordnet. Verschiebe ihn dort zu diesem Mitglied oder melde ihn dort ab. Das Mitglied findest du über die " +
	"Suche in der Mitgliederliste."

// The requested date („Aktiv ab“, registeredSince) or the start date of a registration is after the 30th working
// day from today (platform#272): not saved, nothing sent. The text is German and names the last allowed day.
var ErrRegistrationDateBeyondWindow = PartialWrap(1208)

// „Aktiv ab“ of a metering point of an online EEG cannot be changed by this save: its registration is running
// (registeredSince), or it is active (activeSince; only the support changes it). Same day is accepted (platform#272).
var ErrMeterDateLocked = PartialWrap(1209)

// An invalid e-mail address of a member (create or update); the text names the address (model.AddressError).
var ErrInvalidParticipantEmail = PartialWrap(1110)

// A new member with direct debit (CORE or B2B) needs an IBAN.
var ErrDebitWithoutIban = PartialWrap(1112)

// DebitWithoutIbanText is the German text of ErrDebitWithoutIban.
const DebitWithoutIbanText = "Für die Einzugsart CORE oder B2B braucht das Mitglied eine IBAN."

// The sheet named for the master data import is not in the uploaded workbook.
var ErrImportSheetMissing = PartialWrap(1064)

// ImportSheetMissingText is the German text of ErrImportSheetMissing; %s is the sheet name.
const ImportSheetMissingText = "Das Blatt „%s“ gibt es in der Datei nicht. Trage unter „Sheet-Name“ den Namen des " +
	"Blatts mit den Stammdaten ein."

var ErrEdaCommunication = PartialWrap(5000)
var ErrRequestEnergyData = PartialWrap(5100)
var ErrRevokeMeter = PartialWrap(5010)

// The reason of a revoke is longer than CMRevoke allows (50 characters). (5010 above is a failed MQTT send; the
// receivers are checked before the first send, so it does not stem from a missing grid operator.)
var ErrRevokeReason = PartialWrap(5011)

// A revoke request for a metering point that cannot be revoked as asked (not of the member, no grid operator).
var ErrRevokeRequest = PartialWrap(5012)

// A revoke of which at least one metering point has no active entry of the member: nothing is sent.
var ErrRevokeNotActive = PartialWrap(5013)

// A revoke request without consent end: nothing is sent.
var ErrRevokeConsentEnd = PartialWrap(5014)

var ErrFindMeter = PartialWrap(3100)
var ErrUpdateMeter = PartialWrap(3101)

var ErrGetTariff = PartialWrap(4000)
var ErrUpdateTariff = PartialWrap(4001)
var ErrTariffUtilized = PartialWrap(4002)

// Archiving a tariff waited too long for a running bulk change of the community (409).
var ErrTariffLocked = PartialWrap(CodeTariffLocked)

// Bulk change of the support (konzept-massenaenderungen.md): rule outside the matrix or no hits (400), a hit twice
// in the apply request (400), a hit that is not (or no longer) in the community (400 "preview outdated"), unknown
// community (404), another bulk change or a tariff archive of the community or creditor id is running (409),
// database failure (500).
var ErrBulkRule = PartialWrap(CodeBulkRule)
var ErrBulkDuplicateItem = PartialWrap(CodeBulkDuplicateItem)
var ErrBulkStalePreview = PartialWrap(CodeBulkStalePreview)
var ErrBulkUnknownTenant = PartialWrap(CodeBulkUnknownTenant)
var ErrBulkLocked = PartialWrap(CodeBulkLocked)
var ErrBulkChange = PartialWrap(CodeBulkChange)

// The token has no user name: apply would leave "last modified by" empty (403).
var ErrBulkNoUser = PartialWrap(CodeBulkNoUser)

// The request body is larger than the limit of the bulk change routes (413).
var ErrBulkTooLarge = PartialWrap(CodeBulkTooLarge)

// The COMMIT of a bulk apply failed: whether the change took effect is not known (500). 6105 means "nothing
// changed".
var ErrBulkOutcomeUnknown = PartialWrap(CodeBulkOutcomeUnknown)

var ErrGetUser = PartialWrap(9000)

type LogMessage struct {
	Kind        string `json:"kind"`
	Identifier  string `json:"metering_point"`
	MessageCode string `json:"message_code"`
	Message     string `json:"message"`
}

func NewLogMessage(kind, identifier string, messageCode, messageDesc string) *LogMessage {
	return &LogMessage{
		Kind:        kind,
		Identifier:  identifier,
		MessageCode: messageCode,
		Message:     messageDesc,
	}
}

func NewLogMessageFromVfeegError(identifier string, err error) *LogMessage {
	lm := &LogMessage{Kind: "ERROR", Identifier: identifier}
	var e *VfeegError
	switch {
	case errors.As(err, &e):
		lm.MessageCode = fmt.Sprintf("E_DB_%d", e.Code)
		lm.Message = UserText(e.Err)
	default:
		lm.MessageCode = "E_UNDEFINED_0"
		lm.Message = UserText(err)
	}
	return lm
}

type Log struct {
	Operation string        `json:"operation"`
	Messages  []*LogMessage `json:"messages"`
}

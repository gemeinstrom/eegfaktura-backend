package database

import (
	"context"
	"fmt"
	"strings"

	"at.ourproject/vfeeg-backend/model"
	"github.com/jjeffery/civil"
	log "github.com/sirupsen/logrus"
	"gopkg.in/guregu/null.v4"
)

// importSheet is the state of the import while its rows stream by: the column map of the header and the members
// found so far.
type importSheet struct {
	ctx                  context.Context
	colMap               map[string]int
	participants         []*model.EegParticipant
	rejectedCommunityIds map[string]bool
	gridOperatorName     func(id string) string
	online               bool
	communityId          string
	tariffs              *importTariffs
	importLog            *model.Log
}

// setHeader remembers the column positions of the header row.
func (s *importSheet) setHeader(cols []string) {
	for i, c := range cols {
		s.colMap[strings.ToLower(c)] = i
	}
}

// dataRow imports one row: a metering point of a member, the member created with its first row. A row that cannot be
// taken over is reported in the import log and skipped.
func (s *importSheet) dataRow(row int, cols []string) {
	r := importRow{s: s, cols: cols, number: row}
	// the column "Netzbetreiber" (A) is optional and only compared (platform#107)
	if !r.communityOk() {
		return
	}
	firstname, lastname, ok := r.names()
	if !ok {
		return
	}
	role, ok := r.direction()
	if !ok {
		return
	}
	// tolerant towards case and surrounding blanks
	cpStatus := strings.ToUpper(strings.TrimSpace(r.get("Zählpunktstatus", "Metering Point State")))
	if cpStatus != "ACTIVE" && cpStatus != "ACTIVATED" && cpStatus != "REGISTERED" && cpStatus != "NEW" {
		s.importLog.Messages = append(s.importLog.Messages,
			model.NewLogMessage("ERROR", fmt.Sprintf("%s %s", firstname, lastname), "E_PARTICIPANT_1000",
				meteringPointStatusText(row, cpStatus)))
		log.WithContext(s.ctx).Warn("Import row skipped: participant has wrong status")
		return
	}

	participant := s.participant(r, firstname, lastname, cpStatus)
	// the first non-empty member tariff of the member's rows, like the direct debit type
	s.tariffs.noteMember(participant, r.get(importMemberTariffColumn, importMemberTariffColumn),
		row, fmt.Sprintf("%s %s", firstname, lastname), s.importLog)
	meteringPointId := r.meterId()
	if len(meteringPointId) != 33 {
		r.reject(meteringPointId, "E_COUNTERPOINT_1000", meteringPointLengthText(row, meteringPointId),
			"Metering Point -%s- does not fulfill requirements! Len not equal 33. -> Not Included", meteringPointId)
		return
	}
	participant.MeteringPoint = append(participant.MeteringPoint, s.meteringPoint(r, meteringPointId, role, cpStatus))
}

// participant is the member of the row: the one of an earlier row (its direct debit type is completed) or a new one.
func (s *importSheet) participant(r importRow, firstname, lastname, cpStatus string) *model.EegParticipant {
	if p, ok := findParticipant(s.participants, firstname, lastname); ok {
		// member on several rows: the first non-empty direct debit type counts,
		// a different one on a later row is reported
		debit := importDebitType(r.get("Einzugsart", "DebitType"), r.number, firstname, lastname, s.importLog)
		switch {
		case !debit.Valid:
		case !p.BankAccount.SepaDirectDebit.Valid:
			p.BankAccount.SepaDirectDebit = debit
		case p.BankAccount.SepaDirectDebit.String != debit.String:
			s.importLog.Messages = append(s.importLog.Messages, model.NewLogMessage(
				"WARNING",
				fmt.Sprintf("%s %s", firstname, lastname),
				"W_DEBIT_TYPE_CONFLICT",
				fmt.Sprintf("%s: Das Mitglied hat in mehreren Zeilen verschiedene Einzugsarten (%s, %s). Ein "+
					"neues Mitglied bekommt die erste.", importCell(r.number, "Einzugsart"),
					p.BankAccount.SepaDirectDebit.String, debit.String)))
		}
		return p
	}

	businessRole := "EEG_PRIVATE"
	if strings.ToLower(r.get("BusinessRole", "BusinessRole")) == "business" {
		businessRole = "EEG_BUSINESS"
	}
	street, streetNumber := r.get("Straße", "Street"), r.get("Hausnummer", "Street Number")
	zip, city := r.get("PLZ", "ZIP"), r.get("Ort", "City")
	participant := &model.EegParticipant{
		EegParticipantBase: model.EegParticipantBase{
			ParticipantNumber: null.StringFrom(r.get("MitgliedsNr", "ParticipantNr")),
			FirstName:         firstname,
			LastName:          lastname,
			TitleBefore:       null.StringFrom(r.get("TitelVor", "TitleBefor")),
			TitleAfter:        null.StringFrom(r.get("TitelNach", "TitleAfter")),
			BusinessRole:      businessRole,
			Status:            processStatus(cpStatus),
			ParticipantSince:  r.participantSince(),
			MeteringPoint:     []*model.MeteringPoint{},
			VatNumber:         importOptionalText(r.get("UmsatzsteuerNr", "vatNumber")),
			Version:           0,
		},
		ResidentAddress: model.Address{Type: model.RESIDENCE, Street: null.StringFrom(street),
			StreetNumber: null.StringFrom(streetNumber), Zip: null.StringFrom(zip), City: null.StringFrom(city)},
		BillingAddress: model.Address{Type: model.BILLING, Street: null.StringFrom(street),
			StreetNumber: null.StringFrom(streetNumber), Zip: null.StringFrom(zip), City: null.StringFrom(city)},
		BankAccount: model.BankInfo{
			Iban:             null.StringFrom(r.get("IBAN", "IBAN")),
			Owner:            null.StringFrom(r.get("Kontoinhaber", "Accountname")),
			BankName:         null.StringFrom(r.get("Bankname", "Bankname")),
			MandateReference: importOptionalText(r.get("MandatRef", "MandateRef")),
			MandateDate:      r.date("MandatDat", "MandateDat", nil),
			SepaDirectDebit:  importDebitType(r.get("Einzugsart", "DebitType"), r.number, firstname, lastname, s.importLog),
		},
		Contact: model.ContactInfo{
			Email: importEmail(r.get("email", "email"), r.number, firstname, lastname, s.importLog),
			Phone: null.StringFrom(r.get("TelefonNr", "phonenr")),
		},
	}
	s.participants = append(s.participants, participant)
	return participant
}

// meteringPoint is the metering point of the row; its grid operator comes from the number (the column is optional).
func (s *importSheet) meteringPoint(r importRow, meteringPointId string, role model.DirectionType, cpStatus string) *model.MeteringPoint {
	givenGridOperator := strings.ToUpper(strings.TrimSpace(r.get("Netzbetreiber", "Grid Operator")))
	gridOperatorId, gridOperatorNameValue := importGridOperator(meteringPointId, r.number, givenGridOperator, s.gridOperatorName, s.importLog)
	firstOfYear := civil.DateFor(importToday().Year(), 1, 1)
	return &model.MeteringPoint{
		GridOperatorId:   gridOperatorId,
		GridOperatorName: gridOperatorNameValue,
		MeteringPoint:    meteringPointId,
		Transformer:      null.String{},
		Direction:        role,
		Status:           meteringPointStatus(cpStatus),
		ProcessState:     processStatus(cpStatus),
		TariffId:         s.tariffs.meter(r.get(importMeterTariffColumn, importMeterTariffColumn), r.number, meteringPointId, role, s.importLog),
		EquipmentNumber:  r.text("EquipmentNr", "EquipmentNr"),
		EquipmentName:    r.text("ObjektName", "ObjectName"),
		RegisteredSince:  r.registeredSince(),
		InverterId:       null.String{},
		PartFact:         r.partFact(),
		Street:           null.StringFrom(r.get("Straße", "Street")),
		StreetNumber:     null.StringFrom(r.get("Hausnummer", "Street Number")),
		City:             null.StringFrom(r.get("Ort", "City")),
		Zip:              null.StringFrom(r.get("PLZ", "ZIP")),
		State: &model.MeterState{
			ActiveSince:   r.date("registriert seit", "registriert since", &firstOfYear),
			InactiveSince: civil.NullDate{Date: civil.DateFor(2999, 12, 31), Valid: true},
			Active:        1,
			Flag:          1,
		},
	}
}

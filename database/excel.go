package database

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"at.ourproject/vfeeg-backend/gridoperator"
	"at.ourproject/vfeeg-backend/model"
	"github.com/doug-martin/goqu/v9"
	"github.com/jjeffery/civil"
	log "github.com/sirupsen/logrus"
	"github.com/xuri/excelize/v2"
	"gopkg.in/guregu/null.v4"
)

type ExcelRepository interface {
	ImportMasterdataFromExcel(ctx context.Context, r io.Reader, filename, sheet, tenant string) error
}

// Unzip limits for uploaded workbooks (excelize allows 16 GB unzipped by default).
// The limit is the sum of all parts, including images and styles. Uploads are capped at
// 15 MB by the ingress; the shipped test workbooks and typical templates unzip to a few MB,
// so 128 MiB leaves headroom. Worksheets above 16 MiB (the excelize default) are unzipped
// to a temp file instead of memory.
const (
	excelUnzipSizeLimit    = 128 << 20
	excelUnzipXMLSizeLimit = 16 << 20
)

// openReader opens an uploaded workbook with its own temp directory. The returned cleanup
// closes the file and removes the temp directory; on error or panic nothing is left behind.
func openReader(r io.Reader, filename string) (*excelize.File, func(), error) {
	tmpDir, err := os.MkdirTemp("", "excel-import-")
	if err != nil {
		return nil, nil, err
	}
	handedOver := false
	defer func() {
		if !handedOver {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	f, err := excelize.OpenReader(r, excelize.Options{
		UnzipSizeLimit:    excelUnzipSizeLimit,
		UnzipXMLSizeLimit: excelUnzipXMLSizeLimit,
		TmpDir:            tmpDir,
	})
	if err != nil {
		if f != nil {
			_ = f.Close()
		}
		return nil, nil, err
	}
	f.Path = filename
	handedOver = true
	return f, func() {
		_ = f.Close()
		_ = os.RemoveAll(tmpDir)
	}, nil
}

func (db *sqlDatabase) ImportMasterdataFromExcel(ctx context.Context, r io.Reader, filename, sheet, tenant string) error {
	f, cleanup, err := openReader(r, filename)
	if err != nil {
		return err
	}
	defer cleanup()

	rows, err := f.Rows(sheet)
	if err != nil {
		log.WithContext(ctx).Error(err)
		var missing excelize.ErrSheetNotExist
		if errors.As(err, &missing) {
			return model.ErrImportSheetMissing(fmt.Errorf(model.ImportSheetMissingText, missing.SheetName))
		}
		return err
	}
	defer rows.Close()

	gridOperators, err := db.GetGridOperators(ctx)
	if err != nil {
		return err
	}

	gridOperatorName := func(id string) string {
		name, ok := gridOperators[id]
		if ok {
			return name
		}
		return ""
	}

	eeg, err := db.GetEegById(ctx, tenant)
	if err != nil {
		return err
	}

	tariffs, err := db.GetTariff(ctx, strings.ToUpper(tenant))
	if err != nil {
		return err
	}

	importLog := &model.Log{Operation: "Excel Master Data Import", Messages: []*model.LogMessage{}}
	importTariffs := newImportTariffs(tariffs)
	participants := transformExcelData(ctx, rows, gridOperatorName, eeg.Online, eeg.CommunityId, importTariffs, importLog)
	log.WithContext(ctx).Debugf("LEN _ Import participants: %v", len(participants))

	db.reportDuplicateParticipantNumbers(ctx, strings.ToUpper(tenant), participants, importLog)

	defaultDebit := 0
	joiningFeeMembers, joiningFeeTariffs := 0, map[string]bool{}
	for _, p := range participants {
		name := fmt.Sprintf("%s %s", p.FirstName, p.LastName)
		memberTariff, tariffHints := importTariffs.memberTariff(p, name)
		if memberTariff != nil {
			p.TariffId = null.StringFrom(memberTariff.Id.String())
		}
		// Jeder Teilnehmer läuft in seiner eigenen Transaktion — ein Fehler wird
		// protokolliert, die restlichen Zeilen werden trotzdem importiert.
		if err := db.ImportParticipant(ctx, strings.ToUpper(tenant), "excel", p); err != nil {
			importLog.Messages = append(importLog.Messages, model.NewLogMessageFromVfeegError(name, err))
			log.WithContext(ctx).Errorf("Error Import Participant from Excel: %s", err.Error())
			continue
		}
		// only a member the import created gets an id; for an existing one it only adds metering points
		if len(p.Id) == 0 {
			if m := importTariffs.existingMemberHint(p, name); m != nil {
				importLog.Messages = append(importLog.Messages, m)
			}
			continue
		}
		importLog.Messages = append(importLog.Messages, tariffHints...)
		if memberTariff != nil && memberTariff.JoiningFee > 0 {
			joiningFeeMembers++
			joiningFeeTariffs[memberTariff.Name] = true
		}
		if missesDebitType(p) {
			defaultDebit++
		}
	}
	if m := defaultDebitTypeMessage(defaultDebit); m != nil {
		importLog.Messages = append(importLog.Messages, m)
	}
	if m := joiningFeeMessage(joiningFeeMembers, joiningFeeTariffs); m != nil {
		importLog.Messages = append(importLog.Messages, m)
	}

	if len(importLog.Messages) > 0 {
		err = db.SaveNotificationFromMap(CreateNotificationMessageFromLog(importLog), tenant,
			model.N_TYPE_NOTIFICATION, model.N_PROCESS_IMPORT_EXCEL, "ADMIN")
		if err != nil {
			log.WithContext(ctx).Error(err)
		}
	}

	return err
}

// reportDuplicateParticipantNumbers warnt (ohne die Zeilen abzulehnen), wenn eine
// MitgliedsNr in der Datei mehrfach vorkommt oder im Bestand bereits an ein ANDERES
// Mitglied vergeben ist. Re-Import-Zeilen eines bestehenden Mitglieds (gleicher
// Name) lösen keine Warnung aus.
func (db *sqlDatabase) reportDuplicateParticipantNumbers(ctx context.Context, tenant string, participants []*model.EegParticipant, importLog *model.Log) {
	byNumber := map[string][]*model.EegParticipant{}
	for _, p := range participants {
		if nr := p.ParticipantNumber.String; nr != "" {
			byNumber[nr] = append(byNumber[nr], p)
		}
	}
	if len(byNumber) == 0 {
		return
	}

	for nr, ps := range byNumber {
		if len(ps) > 1 {
			names := make([]string, len(ps))
			for i, p := range ps {
				names[i] = fmt.Sprintf("%s %s", p.FirstName, p.LastName)
			}
			importLog.Messages = append(importLog.Messages, model.NewLogMessage(
				"WARNING",
				nr,
				"W_PARTICIPANT_NR_DUP",
				fmt.Sprintf("Spalte „MitgliedsNr“: Die Mitgliedsnummer %s steht in der Datei bei mehreren Mitgliedern "+
					"(%s). Die Zeilen werden trotzdem übernommen; bitte prüfe die Nummern.", nr, strings.Join(names, ", ")),
			))
		}
	}

	type existingParticipant struct {
		Number    string `db:"participantNumber"`
		FirstName string `db:"firstname"`
		LastName  string `db:"lastname"`
	}
	stmt, _, err := pgDialect.From("base.participant").
		Select("participantNumber", "firstname", "lastname").
		Where(
			goqu.C("tenant").Eq(tenant),
			goqu.C("participantNumber").IsNotNull(),
			goqu.C("participantNumber").Neq("")).ToSQL()
	if err != nil {
		log.WithContext(ctx).WithError(err).Warn("duplicate participant number check skipped")
		return
	}
	var existing []existingParticipant
	if err := db.db.SelectContext(ctx, &existing, stmt); err != nil {
		log.WithContext(ctx).WithError(err).Warn("duplicate participant number check skipped")
		return
	}
	for _, e := range existing {
		for _, p := range byNumber[e.Number] {
			if p.FirstName != e.FirstName || p.LastName != e.LastName {
				importLog.Messages = append(importLog.Messages, model.NewLogMessage(
					"WARNING",
					e.Number,
					"W_PARTICIPANT_NR_DUP",
					fmt.Sprintf("Spalte „MitgliedsNr“: Die Mitgliedsnummer %s ist schon an das bestehende Mitglied %s %s "+
						"vergeben (in der Datei bei %s %s). Die Zeilen werden trotzdem übernommen; bitte prüfe die Nummer.",
						e.Number, e.FirstName, e.LastName, p.FirstName, p.LastName),
				))
			}
		}
	}
}

func CreateNotificationMessageFromLog(logMsg *model.Log) map[string]interface{} {
	return map[string]interface{}{
		"type":     logMsg.Operation,
		"messages": logMsg.Messages,
	}
}

// ExportMasterdataToExcel writes the master data workbook. joiningFees maps an EEG tariff id to its joining fee
// (> 0 only); feeStates is the optional list web fetched from billing (nil: column "Status" stays empty).
func ExportMasterdataToExcel(ctx context.Context, participants []*model.EegParticipant, eeg *model.Eeg, tariffMap map[string]string,
	joiningFees map[string]float64, feeStates []model.JoiningFeeState) (*bytes.Buffer, error) {
	f := excelize.NewFile()
	defer func() {
		if err := f.Close(); err != nil {
			log.WithContext(ctx).WithField("tenant", eeg.Id).WithError(err).Error("Error while closing file")
		}
	}()

	err := generateEegMastersheet(f, eeg)
	if err != nil {
		return nil, err
	}
	err = generateParticipantMastersheet(ctx, f, byMemberNumber(participants), tariffMap, joiningFees, feeStates)
	if err != nil {
		return nil, err
	}

	_ = f.DeleteSheet("Sheet1")
	return f.WriteToBuffer()
}

// byMemberNumber orders the members of the export by member number (08.11.2026): numbers numerically ("2" before
// "10"), then numbers with other characters alphabetically, members without a number last; equal numbers keep their
// order. A copy: the caller's slice stays as it is.
func byMemberNumber(participants []*model.EegParticipant) []*model.EegParticipant {
	sorted := append([]*model.EegParticipant(nil), participants...)
	rank := func(p *model.EegParticipant) (int, int64, string) {
		nr := strings.TrimSpace(p.ParticipantNumber.String)
		if nr == "" {
			return 2, 0, ""
		}
		if n, err := strconv.ParseInt(nr, 10, 64); err == nil {
			return 0, n, nr
		}
		return 1, 0, strings.ToLower(nr)
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		gi, ni, si := rank(sorted[i])
		gj, nj, sj := rank(sorted[j])
		if gi != gj {
			return gi < gj
		}
		if ni != nj {
			return ni < nj
		}
		return si < sj
	})
	return sorted
}

func generateEegMastersheet(f *excelize.File, eeg *model.Eeg) error {

	styleId, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Size: 10.0}})
	styleIdHeader, err := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Bold: true, Size: 10.0},
		Alignment: &excelize.Alignment{Vertical: "top", WrapText: true},
	})
	styleIdHeaderTop, err := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Bold: true, Size: 11.0},
		Alignment: &excelize.Alignment{Vertical: "top", WrapText: true},
		Fill: excelize.Fill{
			Type:    "pattern",
			Pattern: 1,
			Color:   []string{"#cccccc"},
			Shading: 0,
		},
	})

	line := 1
	sheet := eeg.RcNumber
	_, err = f.NewSheet(sheet)
	if err != nil {
		return err
	}

	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{"EEG"})
	_ = f.SetRowStyle(sheet, 1, 1, styleIdHeaderTop)
	line += 1
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{
		"Kurzname", "Bezeichnung", "Gemeinschafts-ID", "Ponton",
	})
	_ = f.SetRowStyle(sheet, line, line, styleIdHeader)
	line += 1
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{
		eeg.Name, eeg.Description, eeg.CommunityId, eeg.Online,
	})
	_ = f.SetRowStyle(sheet, line, line, styleId)

	line += 2
	// Net Operator
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{"Netz"})
	_ = f.SetRowStyle(sheet, line, line, styleIdHeaderTop)
	line += 1
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{
		"Netzbetreiber", "Netzbetreiber Name", "Verteilung",
	})
	_ = f.SetRowStyle(sheet, line, line, styleIdHeader)
	line += 1
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{
		eeg.GridOperator, eeg.OperatorName, eeg.AllocationMode,
	})
	_ = f.SetRowStyle(sheet, line, line, styleId)

	line += 2
	// Contact
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{"Kontakt"})
	_ = f.SetRowStyle(sheet, line, line, styleIdHeaderTop)
	line += 1
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{
		"Kontaktperson", "E-Mail", "TelefonNr.", "PLZ", "Wohnort", "Straße", "StraßenNr.", "Web Seite",
	})
	_ = f.SetRowStyle(sheet, line, line, styleIdHeader)
	line += 1
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{
		eeg.ContactPerson.String, eeg.Email.String, eeg.Phone.String, eeg.Zip, eeg.City, eeg.Street, eeg.StreetNumber, eeg.Website.String,
	})
	_ = f.SetRowStyle(sheet, line, line, styleId)

	line += 2
	// Bank Account
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{"Bankdaten"})
	_ = f.SetRowStyle(sheet, line, line, styleIdHeaderTop)
	line += 1
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{
		"Kontoinhaber", "IBAN",
	})
	_ = f.SetRowStyle(sheet, line, line, styleIdHeader)
	line += 1
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{
		eeg.Owner.String, eeg.Iban.String,
	})
	_ = f.SetRowStyle(sheet, line, line, styleId)

	line += 2
	// Business
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{"Geschäftliches"})
	_ = f.SetRowStyle(sheet, line, line, styleIdHeaderTop)
	line += 1
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{
		"Rechtsform", "Geschäftsnummer", "Verrechnungsinterval", "Ust.", "SteuerNr.",
	})
	_ = f.SetRowStyle(sheet, line, line, styleIdHeader)
	line += 1
	_ = f.SetSheetRow(sheet, fmt.Sprintf("A%d", line), &[]interface{}{
		eeg.Legal, eeg.BusinessNr.String, eeg.SettlementInterval, eeg.VatNumber.String, eeg.TaxNumber.String,
	})
	_ = f.SetRowStyle(sheet, line, line, styleId)

	_ = f.SetColWidth(sheet, "A", "B", 25.0)
	_ = f.SetColWidth(sheet, "C", "C", 35.0)
	_ = f.SetColWidth(sheet, "D", "H", 20.0)

	return nil
}

// labels of the derived member status in the master data export (decision 20.10.2026, platform#165)
var memberActivityLabel = map[model.MemberActivityType]string{
	model.MemberActive:   "aktiv",
	model.MemberPending:  "in Anmeldung",
	model.MemberInactive: "inaktiv",
}

// germanDate shows "YYYY-MM-DD" as "TT.MM.JJJJ"; any other text as sent.
func germanDate(s string) string {
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t.Format("02.01.2006")
	}
	return s
}

// joiningFeeStatus is the text of the column "Beitrittsgebühr Status" (konzept-beitrittsgebuehr.md, Erweiterung
// 27.10.2026, same texts and order as the member details in eegfaktura-web): a final document with the fee, then a
// payment outside eegfaktura, then the tariff (no fee: nothing will be charged, also not a request), then a request,
// then whether the member was billed with energy. Without a fee the cell stays empty (web: „kein Tarif mit
// Beitrittsgebühr“), so a community without joining fees gets no column full of hints. s is the member's entry of
// billing's list (nil: no entry, i.e. no final document yet), fee the joining fee of the member's EEG tariff.
func joiningFeeStatus(s *model.JoiningFeeState, fee float64) string {
	if s == nil {
		s = &model.JoiningFeeState{}
	}
	switch {
	case s.JoiningFee != nil:
		return fmt.Sprintf("verrechnet mit %s vom %s", s.JoiningFee.DocumentNumber, germanDate(s.JoiningFee.DocumentDate))
	case s.PaidExternally != nil:
		text := "außerhalb bezahlt am " + germanDate(s.PaidExternally.PaidOn)
		if s.PaidExternally.Note != "" {
			text += " (" + s.PaidExternally.Note + ")"
		}
		return text
	case fee <= 0:
		return ""
	case s.Requested:
		return "zur Verrechnung im nächsten Abrechnungslauf vorgemerkt"
	case !s.EnergyBilled:
		return "offen – wird mit der ersten Energieabrechnung verrechnet"
	default:
		return "nicht verrechnet – Mitglied wurde schon abgerechnet"
	}
}

func generateParticipantMastersheet(ctx context.Context, f *excelize.File, participants []*model.EegParticipant, tariffMap map[string]string,
	joiningFees map[string]float64, feeStates []model.JoiningFeeState) error {

	getTariffName := func(id string) string {
		name, ok := tariffMap[id]
		if !ok {
			return ""
		}
		return name
	}

	// Only the tenant's own members are looked up below, so entries for other participant ids are ignored.
	feeState := map[string]*model.JoiningFeeState{}
	for i := range feeStates {
		feeState[strings.ToLower(feeStates[i].ParticipantId)] = &feeStates[i]
	}
	getJoiningFee := func(tariffId string) interface{} {
		if fee, ok := joiningFees[tariffId]; ok && fee > 0 {
			return fee
		}
		return ""
	}
	// without a list from billing (older web, billing not reachable) the column stays empty
	getJoiningFeeStatus := func(c *model.EegParticipant) string {
		if feeStates == nil {
			return ""
		}
		return joiningFeeStatus(feeState[strings.ToLower(c.Id.String())], joiningFees[c.TariffId.String])
	}

	getNullDate := func(d civil.NullDate) string {
		if !d.Valid {
			return ""
		}
		return d.Date.String()
	}

	styleId, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Size: 10.0}})
	styleDateId, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Size: 10.0}, NumFmt: 14})
	styleIdHeader, err := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Bold: true, Size: 10.0},
		Alignment: &excelize.Alignment{Vertical: "top", WrapText: true},
	})
	styleIdDate, err := f.NewStyle(&excelize.Style{
		Font:   &excelize.Font{Size: 10.0},
		NumFmt: 14,
	})
	styleIdAmount, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Size: 10.0}, NumFmt: 2})

	sheet := "Mitglieder"
	_, err = f.NewSheet(sheet)
	if err != nil {
		return err
	}

	sw, err := f.NewStreamWriter(sheet)
	if err != nil {
		return err
	}

	err = sw.SetColWidth(1, 1, 5.0)
	err = sw.SetColWidth(2, 3, 30.0)
	colNr, _ := excelize.ColumnNameToNumber("F")
	err = sw.SetColWidth(colNr, colNr, 12.0)
	err = sw.SetColWidth(colNr+1, colNr+1, 25.0)
	err = sw.SetColWidth(colNr+2, colNr+7, 20.0)
	colNr, _ = excelize.ColumnNameToNumber("O")
	err = sw.SetColWidth(colNr, colNr, 20.0)
	err = sw.SetColWidth(colNr+1, colNr+1, 12.0)
	colNr, _ = excelize.ColumnNameToNumber("R")
	err = sw.SetColWidth(colNr, colNr+1, 20.0)
	colNr, _ = excelize.ColumnNameToNumber("Y")
	err = sw.SetColWidth(colNr, colNr, 32.0)
	err = sw.SetColWidth(colNr+1, colNr+1, 14.0) // Beitrittsgebühr (€)
	err = sw.SetColWidth(colNr+2, colNr+2, 45.0) // Beitrittsgebühr Status
	colNr, _ = excelize.ColumnNameToNumber("AB")
	err = sw.SetColWidth(colNr, colNr, 32.0)
	err = sw.SetColWidth(colNr+2, colNr+2, 8.0)
	err = sw.SetColWidth(colNr+3, colNr+3, 20.0)
	err = sw.SetColWidth(colNr+5, colNr+5, 18.0)
	colNr, _ = excelize.ColumnNameToNumber("AK")
	err = sw.SetColWidth(colNr, colNr+1, 20.0)
	err = sw.SetColWidth(colNr+3, colNr+4, 12.0)
	err = sw.SetColWidth(colNr+5, colNr+5, 30.0)

	line := 1
	header := []interface{}{
		excelize.Cell{Value: "Mit. Nr."},
		excelize.Cell{Value: "Name 1"},
		excelize.Cell{Value: "Name 2"},
		excelize.Cell{Value: "Titel"},
		excelize.Cell{Value: "Status"},
		excelize.Cell{Value: "Mitglied seit."},
		excelize.Cell{Value: "E-Mail"},
		excelize.Cell{Value: "Telefonnummer"},
		excelize.Cell{Value: "Ust."},
		excelize.Cell{Value: "IBAN."},
		excelize.Cell{Value: "Kontoinhaber"},
		excelize.Cell{Value: "Bankname"},
		excelize.Cell{Value: "DebitType"},
		excelize.Cell{Value: "Mandat-Ref."},
		excelize.Cell{Value: "Mandat-Dat."},
		excelize.Cell{Value: "PLZ"},
		excelize.Cell{Value: "Ort"},
		excelize.Cell{Value: "Straße"},
		excelize.Cell{Value: "HausNr."},
		excelize.Cell{Value: ""},
		excelize.Cell{Value: "EEG-Role"},
		excelize.Cell{Value: "teilnahme als"},
		excelize.Cell{Value: "Status"},
		excelize.Cell{Value: importMemberTariffColumn},
		excelize.Cell{Value: "Beitrittsgebühr (€)"},
		excelize.Cell{Value: "Beitrittsgebühr Status"},
		excelize.Cell{Value: "Zählpunkt"},
		excelize.Cell{Value: "ZP-Status"},
		excelize.Cell{Value: "ZpNr."},
		excelize.Cell{Value: "Zählpunktname"},
		excelize.Cell{Value: "registriert"},
		excelize.Cell{Value: "Bezugsrichtung"},
		excelize.Cell{Value: "Teilnahme Fkt."},
		excelize.Cell{Value: "WechselrichterNr."},
		excelize.Cell{Value: "PLZ"},
		excelize.Cell{Value: "Ort"},
		excelize.Cell{Value: "Straße"},
		excelize.Cell{Value: "HausNr."},
		excelize.Cell{Value: "aktiviert"},
		excelize.Cell{Value: "deaktiviert"},
		excelize.Cell{Value: importMeterTariffColumn},
		excelize.Cell{Value: "Umspannwerk"},
	}
	err = sw.SetRow(fmt.Sprintf("A%d", line), header, excelize.RowOpts{StyleID: styleIdHeader, Height: 0.42 * 72})
	for _, c := range participants {
		// platform#165: the member status from its metering points, the stored one stays ACTIVE after leaving
		status := memberActivityLabel[model.MemberActivity(c.MeteringPoint)]
		feeStatus := getJoiningFeeStatus(c)
		for _, m := range c.MeteringPoint {
			line = line + 1
			err = sw.SetRow(fmt.Sprintf("A%d", line),
				[]interface{}{
					excelize.Cell{Value: c.ParticipantNumber.String},
					excelize.Cell{Value: c.FirstName},
					excelize.Cell{Value: c.LastName},
					excelize.Cell{Value: func() string {
						titles := []string{}
						if c.TitleBefore.Valid && c.TitleBefore.String != "" {
							titles = append(titles, c.TitleBefore.String)
						}
						if c.TitleAfter.Valid && c.TitleAfter.String != "" {
							titles = append(titles, c.TitleAfter.String)
						}
						if len(titles) == 0 {
							return ""
						}
						if len(titles) == 1 {
							return titles[0]
						}
						return strings.Join(titles, ", ")
					}()},
					excelize.Cell{Value: status},
					excelize.Cell{Value: getNullDate(c.ParticipantSince), StyleID: styleIdDate},
					excelize.Cell{Value: c.Contact.Email.String},
					excelize.Cell{Value: c.Contact.Phone.String},
					excelize.Cell{Value: c.VatNumber.String},
					excelize.Cell{Value: c.BankAccount.Iban.String},
					excelize.Cell{Value: c.BankAccount.Owner.String},
					excelize.Cell{Value: c.BankAccount.BankName.String},
					excelize.Cell{Value: c.BankAccount.SepaDirectDebit.String},
					excelize.Cell{Value: c.BankAccount.MandateReference.String},
					excelize.Cell{Value: c.BankAccount.MandateDate.Date, StyleID: styleDateId},
					excelize.Cell{Value: c.BillingAddress.Zip.String},
					excelize.Cell{Value: c.BillingAddress.City.String},
					excelize.Cell{Value: c.BillingAddress.Street.String},
					excelize.Cell{Value: c.BillingAddress.StreetNumber.String},
					excelize.Cell{Value: c.CompanyRegisterNumber.String},
					excelize.Cell{Value: c.Role},
					excelize.Cell{Value: func() string {
						if c.BusinessRole == "EEG_PRIVATE" {
							return "Privat"
						} else {
							return "Business"
						}
					}()},
					excelize.Cell{Value: status},
					excelize.Cell{Value: getTariffName(c.TariffId.String), StyleID: styleDateId},
					excelize.Cell{Value: getJoiningFee(c.TariffId.String), StyleID: styleIdAmount},
					excelize.Cell{Value: feeStatus},
					excelize.Cell{Value: m.MeteringPoint},
					excelize.Cell{Value: m.ProcessState},
					excelize.Cell{Value: m.EquipmentNumber.String},
					excelize.Cell{Value: m.EquipmentName.String},
					excelize.Cell{Value: m.RegisteredSince, StyleID: styleDateId},
					excelize.Cell{Value: m.Direction},
					excelize.Cell{Value: fmt.Sprintf("%d %%", m.PartFact)},
					excelize.Cell{Value: m.InverterId.String},
					excelize.Cell{Value: m.Zip.String},
					excelize.Cell{Value: m.City.String},
					excelize.Cell{Value: m.Street.String},
					excelize.Cell{Value: m.StreetNumber.String},
					excelize.Cell{Value: getNullDate(m.State.ActiveSince), StyleID: styleDateId},
					excelize.Cell{Value: getNullDate(m.State.InactiveSince), StyleID: styleDateId},
					excelize.Cell{Value: getTariffName(m.TariffId.String), StyleID: styleDateId},
					excelize.Cell{Value: m.Transformer.String},
				}, excelize.RowOpts{StyleID: styleId})
		}
	}

	setAutoFilter(ctx, f, sheet, len(header), line)
	err = sw.Flush()
	return err
}

// setAutoFilter sets the filter over every header column and all rows (both exports had a fixed A1:AH10: the
// master data columns from AI on and the rows after 10 had no filter). A failure only costs the filter buttons.
func setAutoFilter(ctx context.Context, f *excelize.File, sheet string, columns, lastRow int) {
	lastCell, err := excelize.CoordinatesToCellName(columns, lastRow)
	if err == nil {
		err = f.AutoFilter(sheet, "A1:"+lastCell, nil)
	}
	if err != nil {
		log.WithContext(ctx).WithError(err).Warnf("excel export: no auto filter on sheet %s", sheet)
	}
}

// findParticipant sammelt die Zeilen eines Mitglieds ein (eine Zeile je Zählpunkt).
// Der Abgleich läuft bewusst NUR über Vor-+Nachname: Bestandsdateien vergeben die
// MitgliedsNr teils fortlaufend pro Zeile (nicht pro Mitglied), sie taugt daher
// nicht als Schlüssel. Bekannte Limitation: namensgleiche Personen verschmelzen.
func findParticipant(participants []*model.EegParticipant, firstname, lastname string) (*model.EegParticipant, bool) {
	for _, p := range participants {
		if p.FirstName == firstname && p.LastName == lastname {
			return p, true
		}
	}
	return nil, false
}

func getColumValue(cols []string, values map[string]int, deName, enName string, defaultValue *string) string {
	idx := -1
	if _, ok := values[strings.ToLower(deName)]; ok {
		idx = values[strings.ToLower(deName)]
	} else if _, ok := values[strings.ToLower(enName)]; ok {
		idx = values[strings.ToLower(enName)]
	}

	if idx < 0 {
		if defaultValue != nil {
			return *defaultValue
		}
		return ""
	}
	if idx >= len(cols) {
		if defaultValue != nil {
			return *defaultValue
		}
		return ""
	}
	return cols[idx]
}

var numberPattern = regexp.MustCompile(`^[0-9\\.,]+$`)
var dateStringPattern = regexp.MustCompile(`^\d{1,2}\.\d{1,2}\.\d{4}$`)

func isDate(cell string) bool {
	if len(cell) > 0 && numberPattern.MatchString(cell) {
		return true
	}
	return false
}

func isDateString(cell string) bool {
	if len(cell) > 0 && dateStringPattern.MatchString(cell) {
		return true
	}
	return false
}

func parseExcelDate(cell string) time.Time {
	if isDateString(cell) {
		var d, m, y int
		if _, err := fmt.Sscanf(cell, "%d.%d.%d", &d, &m, &y); err != nil {
			return time.Now()
		}
		return time.Date(y, time.Month(m), d, 0, 0, 0, 0, time.UTC)
	} else if isDate(cell) {
		var excelEpoch = time.Date(1899, time.December, 30, 0, 0, 0, 0, time.UTC)
		var days, _ = strconv.ParseFloat(cell, 64)
		return excelEpoch.Add(time.Second * time.Duration(days*86400))
	}
	return time.Now()
}

// missesDebitType: the member has an IBAN but no direct debit type (column "Einzugsart" missing,
// empty or with an unknown value). Without a type the member is not debited (platform#143).
func missesDebitType(p *model.EegParticipant) bool {
	return strings.TrimSpace(p.BankAccount.Iban.String) != "" && !p.BankAccount.SepaDirectDebit.Valid
}

// defaultDebitTypeMessage is the one import message about members created without a direct debit type
// (platform#143); nil when there are none.
func defaultDebitTypeMessage(n int) *model.LogMessage {
	if n == 0 {
		return nil
	}
	members := fmt.Sprintf("%d neue Mitglieder mit IBAN haben", n)
	if n == 1 {
		members = "1 neues Mitglied mit IBAN hat"
	}
	return model.NewLogMessage(
		"WARNING",
		"Einzugsart",
		"W_DEBIT_TYPE_DEFAULT",
		members+" keine Einzugsart (Spalte „Einzugsart“ fehlt, ist leer oder unbekannt). Bis dort CORE, B2B "+
			"oder „Kein SEPA“ eingetragen ist, wird nichts per Lastschrift eingezogen.")
}

// importDebitType reads the optional column "Einzugsart" ("DebitType" works too): CORE, B2B, or
// NONE / "Kein SEPA". Case, blanks and hyphens are ignored ("kein-sepa", "Kein  SEPA"). Missing or
// empty stays empty: such a member is not debited (platform#143). Any other value is reported and left
// empty. The value only applies to members the import creates; for an existing member the import
// adds metering points and leaves the master data as it is.
func importDebitType(raw string, row int, firstname, lastname string, importLog *model.Log) null.String {
	v := strings.ToUpper(strings.ReplaceAll(strings.Join(strings.Fields(raw), ""), "-", ""))
	switch v {
	case "":
		return null.String{}
	case model.DebitNone, "KEINSEPA":
		return null.StringFrom(model.DebitNone)
	case model.DebitCore, model.DebitB2B:
		return null.StringFrom(v)
	}
	importLog.Messages = append(importLog.Messages, model.NewLogMessage(
		"WARNING",
		fmt.Sprintf("%s %s", firstname, lastname),
		"W_DEBIT_TYPE_UNKNOWN",
		fmt.Sprintf("%s: Die Einzugsart „%s“ ist unbekannt (erlaubt: CORE, B2B, Kein SEPA oder NONE). Ein neues "+
			"Mitglied wird ohne Einzugsart angelegt und nicht per Lastschrift eingezogen.", importCell(row, "Einzugsart"), raw)))
	return null.String{}
}

// importOptionalText: an empty or blank cell (or no such column) stores NULL, a value without surrounding blanks.
// For "MandatRef" base.billing_masterdata then falls back to the member number; an empty text would be used as the
// mandate reference (W-261124-mm1). For "UmsatzsteuerNr" billing would take a blank as a VAT number and send a
// producer a reverse charge or info document instead of a credit note.
func importOptionalText(raw string) null.String {
	if v := strings.TrimSpace(raw); v != "" {
		return null.StringFrom(v)
	}
	return null.String{}
}

// importEmail normalizes an imported e-mail (trim per ';'-part) and
// validates it against the shared address rule. Invalid addresses are
// not taken over silently: the member is imported without e-mail and
// the row is reported in the import log (admin notification), so the
// tenant admin can correct it.
func importEmail(raw string, row int, firstname, lastname string, importLog *model.Log) null.String {
	normalized, err := model.ValidateEmailList(raw)
	if err != nil {
		m := model.NewLogMessageFromVfeegError(fmt.Sprintf("%s %s", firstname, lastname), err)
		m.Message = fmt.Sprintf("%s: %s Ein neues Mitglied wird ohne E-Mail-Adresse angelegt.", importCell(row, "Email"), m.Message)
		importLog.Messages = append(importLog.Messages, m)
		return null.String{}
	}
	if normalized == "" {
		return null.String{}
	}
	return null.StringFrom(normalized)
}

// transformExcelData reads the rows one after the other (excelize.Rows streams): the sheet is never loaded as a
// whole (#129). A row that cannot be taken over is reported in importLog and skipped (see importSheet.dataRow).
func transformExcelData(ctx context.Context, rows *excelize.Rows, gridOperatorName func(id string) string, online bool, communityId string,
	tariffs *importTariffs, importLog *model.Log) []*model.EegParticipant {
	s := &importSheet{ctx: ctx, colMap: map[string]int{}, participants: []*model.EegParticipant{},
		rejectedCommunityIds: map[string]bool{}, gridOperatorName: gridOperatorName, online: online,
		communityId: communityId, tariffs: tariffs, importLog: importLog}

	row := 0 // the row number in Excel: Next also returns the empty rows
	for rows.Next() {
		row++
		cols, err := rows.Columns(excelize.Options{RawCellValue: true})
		if err != nil || len(cols) == 0 {
			continue
		}
		switch {
		case cols[0] == "[### Leerzeile für Importer ###]":
		case isImportHeaderRow(cols):
			s.setHeader(cols)
		// data row = metering point or name present
		case isImportDataRow(cols, s.colMap):
			s.dataRow(row, cols)
		}
	}
	return s.participants
}

// isImportHeaderRow erkennt die Kopfzeile: früher an "Netzbetreiber" in Spalte A, jetzt (Spalte A
// ist optional) auch an der Überschrift der Zählpunkt-Spalte.
func isImportHeaderRow(cols []string) bool {
	if first := strings.TrimSpace(cols[0]); first == "Netzbetreiber" || first == "Grid Operator" {
		return true
	}
	for _, c := range cols {
		if c = strings.TrimSpace(c); strings.EqualFold(c, "Zählpunkt") || strings.EqualFold(c, "MeteringPoint Id") {
			return true
		}
	}
	return false
}

// isImportDataRow: nach der Kopfzeile ist jede Zeile mit Zählpunkt oder Name eine Datenzeile.
func isImportDataRow(cols []string, colMap map[string]int) bool {
	if len(colMap) == 0 {
		return false
	}
	return len(strings.TrimSpace(getColumValue(cols, colMap, "Zählpunkt", "MeteringPoint Id", nil))) > 0 ||
		len(strings.TrimSpace(getColumValue(cols, colMap, "Name 1", "Name1", nil))) > 0 ||
		len(strings.TrimSpace(getColumValue(cols, colMap, "Name 2", "Name2", nil))) > 0
}

// importCell names a cell of the import file in a hint (platform#279): "Zeile 12, Spalte „Zählpunkt“".
func importCell(row int, column string) string {
	return fmt.Sprintf("Zeile %d, Spalte „%s“", row, column)
}

// nameText: "Name 1" is missing or shorter than 2 characters and "Name 2" cannot be split into last and first name;
// the row is skipped.
func nameText(row int, name2 string) string {
	if strings.TrimSpace(name2) == "" {
		return importCell(row, "Name 1") + ": „Name 1“ fehlt oder ist zu kurz, und „Name 2“ ist leer. Die Zeile wurde " +
			"nicht importiert."
	}
	return fmt.Sprintf("%s: „Name 1“ fehlt oder ist zu kurz, und „Name 2“ (%s) lässt sich nicht in Nachname und "+
		"Vorname teilen. Die Zeile wurde nicht importiert.", importCell(row, "Name 1"), name2)
}

// meteringPointLengthText: the metering point number of the row is not 33 bytes long (the import's check); the member
// is imported without it. 33 characters with a byte count other than 33 means characters outside ASCII (e.g. „Ö“).
func meteringPointLengthText(row int, meteringPointId string) string {
	cell := importCell(row, "Zählpunkt")
	switch n := utf8.RuneCountInString(meteringPointId); {
	case n == 0:
		return cell + ": Die Zählpunktnummer fehlt. Der Zählpunkt wurde nicht importiert."
	case n == 33:
		return cell + ": Die Zählpunktnummer enthält ungültige Zeichen (erlaubt sind Buchstaben ohne Umlaute und " +
			"Ziffern). Der Zählpunkt wurde nicht importiert."
	default:
		return fmt.Sprintf("%s: Die Zählpunktnummer muss 33 Zeichen lang sein (gefunden: %d). Der Zählpunkt wurde "+
			"nicht importiert.", cell, n)
	}
}

// meteringPointStatusText: the row has no metering point status the import takes over; it is skipped.
func meteringPointStatusText(row int, status string) string {
	if status == "" {
		return importCell(row, "Zählpunktstatus") + ": Der Zählpunktstatus fehlt (erlaubt: ACTIVE, ACTIVATED, " +
			"REGISTERED, NEW). Die Zeile wurde nicht importiert."
	}
	return fmt.Sprintf("%s: Der Zählpunktstatus „%s“ ist unbekannt (erlaubt: ACTIVE, ACTIVATED, REGISTERED, NEW). "+
		"Die Zeile wurde nicht importiert.", importCell(row, "Zählpunktstatus"), status)
}

// importGridOperator leitet den Netzbetreiber aus der Zählpunktnummer ab (platform#107). Der Wert
// aus Spalte A wird nur verglichen; eine Abweichung oder Alias-Übersetzung landet als Hinweis im
// Import-Protokoll. Verbindlich setzt ihn die Datenbankschicht (applyGridOperator).
func importGridOperator(meteringPointId string, row int, given string, gridOperatorName func(id string) string, importLog *model.Log) (null.String, null.String) {
	r, ok := gridoperator.FromMeteringPoint(meteringPointId, gridOperatorAlias())
	if !ok {
		return null.String{}, null.String{}
	}
	switch {
	case given != "" && given != r.Id:
		importLog.Messages = append(importLog.Messages, model.NewLogMessage(
			"WARNING",
			meteringPointId,
			"W_GRID_OPERATOR_IGNORED",
			fmt.Sprintf("%s: %s wird nicht verwendet. Der Netzbetreiber %s ergibt sich aus der Zählpunktnummer.",
				importCell(row, "Netzbetreiber"), given, r.Id),
		))
	case r.Aliased && given != r.Id:
		importLog.Messages = append(importLog.Messages, model.NewLogMessage(
			"WARNING",
			meteringPointId,
			"W_GRID_OPERATOR_IGNORED",
			fmt.Sprintf("%s: Der Netzbetreiber %s aus der Zählpunktnummer wird durch %s ersetzt.",
				importCell(row, "Zählpunkt"), r.Prefix, r.Id),
		))
	}
	name := gridOperatorName(r.Id)
	return null.StringFrom(r.Id), null.NewString(name, name != "")
}

func ExportZPListToExcel(ctx context.Context, ebmsMsg *model.EbmsMessage) (*bytes.Buffer, error) {
	f := excelize.NewFile()
	defer func() {
		if err := f.Close(); err != nil {
			log.WithContext(ctx).WithError(err).Error("Error closing file")
		}
	}()

	err := generateZPListMastersheet(ctx, f, ebmsMsg)
	if err != nil {
		return nil, err
	}

	_ = f.DeleteSheet("Sheet1")
	return f.WriteToBuffer()
}

func generateZPListMastersheet(ctx context.Context, f *excelize.File, ebmsMsg *model.EbmsMessage) error {
	styleId, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Size: 10.0}})
	styleIdHeader, err := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Bold: true, Size: 10.0},
		Alignment: &excelize.Alignment{Vertical: "top", WrapText: true},
	})
	styleIdDate, err := f.NewStyle(&excelize.Style{
		Font:   &excelize.Font{Size: 10.0},
		NumFmt: 14,
	})

	sheet := "ZP-List"
	_, err = f.NewSheet(sheet)
	if err != nil {
		return err
	}

	sw, err := f.NewStreamWriter(sheet)
	if err != nil {
		return err
	}

	err = sw.SetColWidth(1, 1, 5.0)
	err = sw.SetColWidth(2, 3, 30.0)
	err = sw.SetColWidth(4, 4, 20.0)
	err = sw.SetColWidth(5, 5, 9.5)
	colNr, _ := excelize.ColumnNameToNumber("G")
	err = sw.SetColWidth(colNr, colNr+3, 12.0)

	line := 1
	zpHeader := []interface{}{
		excelize.Cell{Value: "Nr."},
		excelize.Cell{Value: "Zählpunktname"},
		excelize.Cell{Value: "ConsentID"},
		excelize.Cell{Value: "Bezugsrichtung"},
		excelize.Cell{Value: "Teilnahme-faktor"},
		excelize.Cell{Value: "statische Aufteilung"},
		excelize.Cell{Value: "aktiviert"},
		excelize.Cell{Value: "aktiv seit"},
		excelize.Cell{Value: "aktiv bis"},
	}
	err = sw.SetRow(fmt.Sprintf("A%d", line), zpHeader, excelize.RowOpts{StyleID: styleIdHeader, Height: 0.42 * 72})
	idx := 0
	for _, m := range ebmsMsg.MeterList {
		line = line + 1
		idx += 1
		err = sw.SetRow(fmt.Sprintf("A%d", line),
			[]interface{}{
				excelize.Cell{Value: idx},
				excelize.Cell{Value: m.MeteringPoint},
				excelize.Cell{Value: m.ConsentID},
				excelize.Cell{Value: m.Direction},
				excelize.Cell{Value: m.PartFact},
				excelize.Cell{Value: m.Share},
				excelize.Cell{Value: time.UnixMilli(m.Activation), StyleID: styleIdDate},
				excelize.Cell{Value: time.UnixMilli(m.From), StyleID: styleIdDate},
				excelize.Cell{Value: time.UnixMilli(m.To), StyleID: styleIdDate},
			}, excelize.RowOpts{StyleID: styleId})
	}

	setAutoFilter(ctx, f, sheet, len(zpHeader), line)
	err = sw.Flush()
	return err
}

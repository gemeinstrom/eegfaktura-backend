package database

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"at.ourproject/vfeeg-backend/model"
	"github.com/jjeffery/civil"
	log "github.com/sirupsen/logrus"
	"gopkg.in/guregu/null.v4"
)

// importRow is one data row of the import sheet with the column map of its header.
type importRow struct {
	s      *importSheet
	cols   []string
	number int // the row number in Excel
}

// get is the cell of the column (German name, or the English one of older files); empty when the column is missing.
func (r importRow) get(deName, enName string) string {
	return getColumValue(r.cols, r.s.colMap, deName, enName, nil)
}

// text is the cell as a text that is NULL when empty.
func (r importRow) text(deName, enName string) null.String {
	if val := r.get(deName, enName); len(val) > 0 {
		return null.StringFrom(val)
	}
	return null.String{}
}

// isDateCell tells a date written as text or as Excel serial number (cells are read raw).
func isDateCell(v string) bool { return isDateString(v) || isDate(v) }

// date is the date of the cell, defaultValue (if any) when the cell holds none. Cells are read with RawCellValue:
// a date-formatted cell gives the Excel serial number, not "t.m.jjjj" — parseExcelDate reads both.
func (r importRow) date(deName, enName string, defaultValue *civil.Date) civil.NullDate {
	if v := r.get(deName, enName); isDateCell(v) {
		return civil.NullDate{Date: civil.DateOf(parseExcelDate(v)), Valid: true}
	}
	if defaultValue != nil {
		return civil.NullDate{Date: *defaultValue, Valid: true}
	}
	return civil.NullDate{}
}

// partFact is the allocated share in percent, 100 when missing or unreadable.
func (r importRow) partFact() int {
	// the template column is "Zugeteilte Menge in Prozent"; older files use "Teilnehmerfaktor"/"PartFact"
	val := r.get("Zugeteilte Menge in Prozent", "Allocated Quantity in Percent")
	if len(val) == 0 {
		defaultPartFact := "100"
		val = getColumValue(r.cols, r.s.colMap, "Teilnehmerfaktor", "PartFact", &defaultPartFact)
	}
	val = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(val), "%"))
	f, err := strconv.ParseFloat(strings.ReplaceAll(val, ",", "."), 64)
	if err != nil || f <= 0 {
		return 100
	}
	// percent-formatted cells give the fraction in raw mode (50 % -> "0.5")
	if f < 1 {
		f = f * 100
	}
	return int(math.Round(f))
}

// meterId is the metering point number of the row.
func (r importRow) meterId() string {
	return strings.Trim(r.get("Zählpunkt", "MeteringPoint Id"), " ")
}

// reject reports a row (or its metering point) the import does not take over: a message in the import log and a
// warning in the server log.
func (r importRow) reject(identifier, code, message, logText string, args ...interface{}) {
	r.s.importLog.Messages = append(r.s.importLog.Messages, model.NewLogMessage("ERROR", identifier, code, message))
	log.WithContext(r.s.ctx).Warnf(logText, args...)
}

// communityOk checks the "Gemeinschafts-ID": it is mandatory and must match the target community — it keeps a file
// of another community (or imported in the wrong tenant) from being imported without a word. One message per wrong
// (or missing) id, not one per row of a file that is wrong as a whole.
func (r importRow) communityOk() bool {
	communityId := r.s.communityId
	rowCommunityId := strings.TrimSpace(r.get("Gemeinschafts-ID", "Community Id"))
	if communityId == "" || strings.EqualFold(rowCommunityId, communityId) {
		return true
	}
	if !r.s.rejectedCommunityIds[rowCommunityId] {
		r.s.rejectedCommunityIds[rowCommunityId] = true
		msg := fmt.Sprintf("%s: Die Gemeinschafts-ID %s passt nicht zu dieser Gemeinschaft (%s). Diese "+
			"und alle weiteren Zeilen mit dieser ID wurden nicht importiert. Falsche Datei oder falsche "+
			"Gemeinschaft ausgewählt?", importCell(r.number, "Gemeinschafts-ID"), rowCommunityId, communityId)
		if rowCommunityId == "" {
			msg = fmt.Sprintf("%s: Die Gemeinschafts-ID fehlt. Sie muss in jeder Zeile stehen und zu dieser "+
				"Gemeinschaft passen (%s). Diese und alle weiteren Zeilen ohne ID wurden nicht importiert.",
				importCell(r.number, "Gemeinschafts-ID"), communityId)
		}
		r.reject(rowCommunityId, "E_COMMUNITY_1000", msg, "Import rows skipped: community id does not match target %q", communityId)
	}
	return false
}

// names takes first and last name of "Name 1" and "Name 2"; a "Name 1" shorter than 2 characters leaves "Name 2" to
// be split into last and first name. false (reported) when that fails.
func (r importRow) names() (firstname, lastname string, ok bool) {
	name1, name2 := r.get("Name 1", "Name1"), r.get("Name 2", "Name2")
	if len(name1) < 2 {
		if _, err := fmt.Sscanf(name2, "%s %s", &lastname, &firstname); err != nil {
			r.reject(r.meterId(), "E_PARTICIPANT_1001", nameText(r.number, name2), "Import row skipped: cannot extract name")
			return "", "", false
		}
		return firstname, lastname, true
	}
	return name1, name2, true
}

// direction is the energy direction; an empty cell is the documented default (consumption). A typo would import a
// generation metering point silently as consumption: the row is rejected and reported instead of guessed.
func (r importRow) direction() (model.DirectionType, bool) {
	switch directionVal := strings.ToUpper(strings.TrimSpace(r.get("Energierichtung", "Energy Direction"))); directionVal {
	case "GENERATION":
		return model.GENERATOR, true
	case "CONSUMPTION", "":
		return model.CONSUMPTION, true
	default:
		r.reject(r.meterId(), "E_COUNTERPOINT_1001",
			fmt.Sprintf("%s: Der Wert „%s“ ist unbekannt (erlaubt: CONSUMPTION für Verbrauch, GENERATION "+
				"für Erzeugung oder leer für Verbrauch). Die Zeile wurde nicht importiert.",
				importCell(r.number, "Energierichtung"), directionVal),
			"Import row skipped: unknown energy direction")
		return "", false
	}
}

// importToday is the day of the import; the golden test pins it (otherwise its dates collide on 1 January).
var importToday = civil.Today

// participantSince is "Mitglied seit" (older templates: "Dokument unterschrieben"), today without it.
func (r importRow) participantSince() civil.NullDate {
	memberSince := r.get("Mitglied seit", "member since")
	if len(memberSince) == 0 {
		memberSince = r.get("Dokument unterschrieben", "Document Signature Date")
	}
	if isDateCell(memberSince) {
		excelDate := civil.DateOf(parseExcelDate(memberSince))
		return civil.NullDateFrom(&excelDate)
	}
	today := importToday()
	return civil.NullDateFrom(&today)
}

// registeredSince is the date the metering point is registered since: today for an online community, else the column
// "registriert seit" (not "Mitglied seit", which belongs to the member), 1 January of this year without it.
func (r importRow) registeredSince() civil.Date {
	if r.s.online {
		return importToday()
	}
	if regDateAt := r.get("registriert seit", "registriert since"); isDateCell(regDateAt) {
		return civil.DateOf(parseExcelDate(regDateAt))
	}
	return civil.DateFor(importToday().Year(), 1, 1)
}

func processStatus(state string) model.ProcessStatusType {
	if state == "NEW" {
		return model.NEW
	}
	return model.ACTIVE
}

func meteringPointStatus(state string) model.StatusType {
	if state == "NEW" {
		return model.S_INIT
	}
	return model.S_ACTIVE
}

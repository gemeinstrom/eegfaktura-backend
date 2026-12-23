package database

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/jjeffery/civil"
	"github.com/stretchr/testify/require"
)

// goldenImportFile is the result of the import of the sheet below: every member, metering point and log message.
// A change of the import that changes this file changes what the import does; regenerate it only on purpose with
// GOLDEN_UPDATE=1 go test ./database -run Test_transformExcelData_golden
const goldenImportFile = "testdata/import_golden.json"

func Test_transformExcelData_golden(t *testing.T) {
	const serial20240101 = 45292 // Excel serial for 2024-01-01
	zp := func(n int) string { return fmt.Sprintf("AT0099990000000000000000000000%03d", n) }
	row := func(zpNr interface{}, direction, name1, name2 string, since interface{}, mail, nr, status string, registered interface{}, partFact interface{}, extra ...interface{}) []interface{} {
		return append([]interface{}{"AT009999", testCommunityId, "4020", "Linz", "Weg", "7",
			zpNr, direction, name1, name2, "privat", since, mail, nr, status, registered, partFact}, extra...)
	}
	// Einzugsart, UmsatzsteuerNr, MandatRef, MandatDat, IBAN, Kontoinhaber, Bankname, TelefonNr
	columns := []interface{}{"Einzugsart", "UmsatzsteuerNr", "MandatRef", "MandatDat", "IBAN", "Kontoinhaber", "Bankname", "TelefonNr"}
	rows := [][]interface{}{
		row(zp(1), "CONSUMPTION", "Alice", "Alpha", "15.6.2023", "alice@example.org", "001", "ACTIVE", "1.1.2024", "50",
			"CORE", "ATU12345678", "MAND-1", "1.2.2024", "AT611904300234573201", "Alice Alpha", "Testbank", "0660 1"),
		// the same member on a second row: second metering point, a different debit type is reported
		row(zp(2), "GENERATION", "Alice", "Alpha", "15.6.2023", "alice@example.org", "001", "ACTIVE", serial20240101, "75%",
			"B2B"),
		row(zp(3), "", "Bob", "Beta", serial20240101, "a@b;c@d", "002", "new", "", 0.5),
		row(zp(4), "consumption", "Carl", "Gamma", "", "no-address", "003", "ACTIVATED", "1.6.2022", "50,5"),
		row(zp(5), "SIDEWAYS", "Dora", "Delta", "", "", "004", "ACTIVE", "", ""),
		row(zp(6), "CONSUMPTION", "Emil", "Epsilon", "", "", "005", "BROKEN", "", ""),
		row("AT0099990000000000000000000000", "CONSUMPTION", "Fritz", "Phi", "", "", "006", "ACTIVE", "", ""),
		row(zp(8), "CONSUMPTION", "", "Einwortname", "", "", "007", "ACTIVE", "", ""),
		{"AT009999", "AT00999900000TC000009000000000999", "4020", "Linz", "Weg", "7", zp(9), "CONSUMPTION", "Wrong", "Community",
			"privat", "", "", "008", "ACTIVE", "", ""},
		{"AT009999", "", "4020", "Linz", "Weg", "7", zp(10), "CONSUMPTION", "No", "Community", "privat", "", "", "009", "ACTIVE", "", ""},
		{"", "", "", "", "", "", "", "", "", "", "", "", "", "", "", "", ""},
		row(zp(11), "CONSUMPTION", "Greta", "Gimel", "31.12.2020", "greta@example.org", "010", "REGISTERED", "30.4.2021", "100"),
	}

	// a fixed day of the import: with the real one, "today" and "1 January" are the same value every 1 January
	importToday = func() civil.Date { return civil.DateFor(2026, 6, 15) }
	t.Cleanup(func() { importToday = civil.Today })

	for _, online := range []bool{false, true} {
		f := buildImportSheetWithColumns(t, columns, rows)
		participants, importLog := transformSheet(t, f, online)
		raw, err := json.MarshalIndent(map[string]interface{}{"participants": participants, "log": importLog}, "", "  ")
		require.NoError(t, err)
		got := normalizeGoldenDates(string(raw)) + "\n"

		file := goldenImportFile
		if online {
			file = strings.Replace(goldenImportFile, ".json", "_online.json", 1)
		}
		if os.Getenv("GOLDEN_UPDATE") != "" {
			require.NoError(t, os.WriteFile(file, []byte(got), 0o644))
		}
		want, err := os.ReadFile(file)
		require.NoError(t, err)
		require.Equal(t, strings.ReplaceAll(string(want), "\r\n", "\n"), got, "online=%v", online)
	}
}

// normalizeGoldenDates replaces the dates that depend on the day of the import (today, 1 January of this year).
func normalizeGoldenDates(s string) string {
	today := importToday()
	s = strings.ReplaceAll(s, `"`+today.String()+`"`, `"<today>"`)
	s = strings.ReplaceAll(s, fmt.Sprintf(`"%04d-01-01"`, today.Year()), `"<1 January>"`)
	return regexp.MustCompile(`"<today>T[^"]*"`).ReplaceAllString(s, `"<today>"`)
}

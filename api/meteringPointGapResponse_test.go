package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"at.ourproject/vfeeg-backend/model"
	"github.com/jjeffery/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Finding 8a of the review of platform#310/#311: the answer of the PUT carries the stored supply gaps, not the ones
// the client sent (the update does not write them).
func TestUpdateMeteringPoint_answersTheStoredGaps(t *testing.T) {
	fixToday(t, adToday)
	h := newTestMeteringHandler(t)
	const meter = "AT0030000000000000000000000313401"
	for _, online := range []bool{true, false} {
		f := newAdFixture(t, "TE003134", online, "ACTIVE", "2026-01-01")
		f.meter(meter, "INIT", "REJECTED", "2026-12-01", "2026-11-01")
		f.exec(`INSERT INTO base.meteringpoint_gap (tenant, metering_point_id, participant_id, gap_from, gap_to)
			VALUES ($1, $2, $3, '2026-10-10', '2026-10-14')`, f.tenant, meter, f.participant)

		body := `{"meteringPoint":"` + meter + `","direction":"CONSUMPTION","status":"INIT","processState":"REJECTED","registeredSince":"2027-01-13",` +
			`"participantState":{"activeSince":"2026-11-01","gaps":[{"from":"2020-01-01","to":"2020-01-02"}]}}`
		w := call(h.updateMeteringPoint(), "PUT", body, map[string]string{"pid": f.participant, "mid": meter}, f.tenant)

		require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
		var got model.MeteringPoint
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		require.NotNil(t, got.State)
		assert.Equal(t, []model.MeterGap{{From: civil.DateFor(2026, 10, 10), To: civil.DateFor(2026, 10, 14)}}, got.State.Gaps, "online=%v", online)
	}
}

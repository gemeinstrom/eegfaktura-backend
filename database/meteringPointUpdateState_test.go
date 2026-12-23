package database

import (
	"context"
	"testing"

	"at.ourproject/vfeeg-backend/model"
	"github.com/jjeffery/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/guregu/null.v4"
)

// platform#291: saving a metering point must not reset the state an EDA message set while the member was open.

const pr291Tenant, pr291Participant = "TE000002", "ea9942db-03da-11ee-b82b-5a985b4b033a"

type pr291StoredMeter struct {
	ProcessState string      `db:"process_state"`
	Status       string      `db:"status"`
	Active       int         `db:"active"`
	StatusCode   null.Int    `db:"statusCode"`
	ConsentId    null.String `db:"consent_id"`
	Street       null.String `db:"street"`
	City         null.String `db:"city"`
	ModifiedBy   null.String `db:"modifiedBy"`
}

// pr291InsertMeter writes the metering point directly and removes it after the test.
func pr291InsertMeter(t *testing.T, meter, status, processState string, active int) {
	t.Helper()
	cleanup := func() {
		_, err := testDB.DbInstance.Exec(`DELETE FROM base.meteringpoint WHERE tenant = $1 AND metering_point_id = $2`, pr291Tenant, meter)
		require.NoError(t, err)
	}
	cleanup()
	t.Cleanup(cleanup)
	_, err := testDB.DbInstance.Exec(`INSERT INTO base.meteringpoint (metering_point_id, participant_id, tenant, direction,
		status, process_state, active, street, city, "modifiedAt", "modifiedBy", "registeredSince")
		VALUES ($1, $2, $3, 'CONSUMPTION', $4, $5, $6, 'Alte Gasse', 'Altdorf', now(), 'test', '2026-11-01')`,
		meter, pr291Participant, pr291Tenant, status, processState, active)
	require.NoError(t, err)
}

func pr291ReadMeter(t *testing.T, meter string) pr291StoredMeter {
	t.Helper()
	var s pr291StoredMeter
	require.NoError(t, testDB.DbInstance.QueryRowx(`SELECT process_state, status, active, "statusCode", consent_id, street,
		city, "modifiedBy" FROM base.meteringpoint WHERE tenant = $1 AND metering_point_id = $2`, pr291Tenant, meter).StructScan(&s))
	return s
}

// pr291StaleSave is the body of a client that opened the member before the state changed, with edited address fields.
func pr291StaleSave(meter string, status model.StatusType, processState model.ProcessStatusType, statusCode int64) *model.MeteringPoint {
	return &model.MeteringPoint{MeteringPoint: meter, Direction: model.CONSUMPTION, Status: status, ProcessState: processState,
		StatusCode: null.IntFrom(statusCode), Street: null.StringFrom("Neue Gasse"), City: null.StringFrom("Neudorf"),
		RegisteredSince: civil.DateFor(2026, 11, 1), State: &model.MeterState{}}
}

func Test_UpdateMeteringPoint_onlineKeepsApprovedState(t *testing.T) {
	const meter = "AT0030000000000000000000030291001"
	pr291InsertMeter(t, meter, "INIT", "PENDING", 1)
	db, err := GetDB(context.Background())
	require.NoError(t, err)

	// ZUSTIMMUNG_ECON while the member is open
	consent, code := "consent-291", int16(70)
	require.NoError(t, db.MeteringPointsSetStatus(context.Background(), pr291Tenant, model.APPROVED, &code, []string{meter}, nil, &consent))
	require.Equal(t, "APPROVED", pr291ReadMeter(t, meter).ProcessState)

	m := pr291StaleSave(meter, model.S_INIT, model.PENDING, 56)
	require.NoError(t, db.UpdateMeteringPoint(context.Background(), pr291Tenant, "editor", pr291Participant, meter, true, m))

	s := pr291ReadMeter(t, meter)
	assert.Equal(t, "APPROVED", s.ProcessState)
	assert.Equal(t, "INIT", s.Status)
	assert.Equal(t, 1, s.Active)
	assert.Equal(t, null.IntFrom(70), s.StatusCode, "statusCode")
	assert.Equal(t, null.StringFrom(consent), s.ConsentId, "consent")
	assert.Equal(t, null.StringFrom("Neue Gasse"), s.Street, "edited field saved")
	assert.Equal(t, null.StringFrom("Neudorf"), s.City, "edited field saved")
	assert.Equal(t, null.StringFrom("editor"), s.ModifiedBy)
	// the answer carries the stored state, not the client's
	assert.Equal(t, model.APPROVED, m.ProcessState)
	assert.Equal(t, model.S_INIT, m.Status)
	assert.Equal(t, null.IntFrom(70), m.StatusCode)
	assert.Equal(t, null.StringFrom(consent), m.ConsentId)

	// no row of this participant: nothing stored, no state handed back
	m = pr291StaleSave(meter, model.S_INIT, model.PENDING, 56)
	m.ConsentId = null.StringFrom("client")
	require.NoError(t, db.UpdateMeteringPoint(context.Background(), pr291Tenant, "editor",
		"00000000-0000-4000-8000-000000000000", meter, true, m))
	assert.Empty(t, m.ProcessState)
	assert.Empty(t, m.Status)
	assert.False(t, m.StatusCode.Valid)
	assert.False(t, m.ConsentId.Valid)
}

func Test_UpdateMeteringPoint_onlineKeepsActive(t *testing.T) {
	const meter = "AT0030000000000000000000030291002"
	pr291InsertMeter(t, meter, "ACTIVE", "ACTIVE", 1)
	db, err := GetDB(context.Background())
	require.NoError(t, err)

	m := pr291StaleSave(meter, model.S_INIT, model.NEW, 0)
	require.NoError(t, db.UpdateMeteringPoint(context.Background(), pr291Tenant, "editor", pr291Participant, meter, true, m))

	s := pr291ReadMeter(t, meter)
	assert.Equal(t, "ACTIVE", s.ProcessState)
	assert.Equal(t, "ACTIVE", s.Status)
	assert.Equal(t, 1, s.Active)
	assert.Equal(t, null.StringFrom("Neue Gasse"), s.Street)
	assert.Equal(t, model.ACTIVE, m.ProcessState)
	assert.Equal(t, model.S_ACTIVE, m.Status)
}

// An offline community has no EDA: eegfaktura-web's "Zustand" select for EEG admins (NEW/ACTIVE) sets status (and
// active) as before, the process state is still not taken from the request.
func Test_UpdateMeteringPoint_offlineSetsStatus(t *testing.T) {
	const meter = "AT0030000000000000000000030291003"
	pr291InsertMeter(t, meter, "INACTIVE", "INACTIVE", 0)
	db, err := GetDB(context.Background())
	require.NoError(t, err)

	// „Bereits registriert“
	m := pr291StaleSave(meter, model.S_ACTIVE, model.PENDING, 56)
	require.NoError(t, db.UpdateMeteringPoint(context.Background(), pr291Tenant, "editor", pr291Participant, meter, false, m))
	s := pr291ReadMeter(t, meter)
	assert.Equal(t, "ACTIVE", s.Status)
	assert.Equal(t, 1, s.Active)
	assert.Equal(t, null.IntFrom(56), s.StatusCode)
	assert.Equal(t, "INACTIVE", s.ProcessState, "process state untouched")
	assert.Equal(t, model.INACTIVE, m.ProcessState)
	assert.Equal(t, model.S_ACTIVE, m.Status)

	// „Noch nicht registriert“ sends NEW, which is stored as it is (a known separate error, unchanged here)
	m = pr291StaleSave(meter, model.StatusType("NEW"), model.PENDING, 56)
	require.NoError(t, db.UpdateMeteringPoint(context.Background(), pr291Tenant, "editor", pr291Participant, meter, false, m))
	s = pr291ReadMeter(t, meter)
	assert.Equal(t, "NEW", s.Status)
	assert.Equal(t, 1, s.Active)
	assert.Equal(t, "INACTIVE", s.ProcessState, "process state untouched")
}

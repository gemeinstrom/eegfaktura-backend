package database

import (
	"context"
	"testing"

	"github.com/jjeffery/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// platform#311: support changes or deletes a stored supply gap (ChangeMeteringPointGap).
func TestChangeMeteringPointGap(t *testing.T) {
	ctx := context.Background()
	db, err := GetTestDB(ctx, testDB)
	require.NoError(t, err)

	const tenant, otherTenant = "TE000311", "TE000312"
	const pid = "c3110000-0000-0000-0000-000000000001"
	const otherPid = "c3110000-0000-0000-0000-000000000002"
	const meter = "AT0020001110000010011111311"
	exec := func(q string, args ...interface{}) {
		t.Helper()
		_, err := testDB.DbInstance.Exec(q, args...)
		require.NoError(t, err)
	}
	cleanup := func() { exec(`DELETE FROM base.participant WHERE id IN ($1, $2)`, pid, otherPid) } // cascades to the gaps
	cleanup()
	t.Cleanup(cleanup)
	exec(`INSERT INTO base.participant (id, tenant, firstname, lastname, status, "createdBy", "lastModifiedBy")
		VALUES ($1, $2, 'Gap', 'Test', 'ACTIVE', 'test', 'test'), ($3, $4, 'Gap', 'Other', 'ACTIVE', 'test', 'test')`,
		pid, tenant, otherPid, otherTenant)
	d := func(s string) civil.Date {
		v, err := civil.ParseDate(s)
		require.NoError(t, err)
		return v
	}
	dp := func(s string) *civil.Date { v := d(s); return &v }
	// reset: gaps 10.-14. and 20.-24. of the member, and the same range 10.-14. of another tenant's member
	reset := func() {
		exec(`DELETE FROM base.meteringpoint_gap WHERE metering_point_id = $1`, meter)
		exec(`INSERT INTO base.meteringpoint_gap (tenant, metering_point_id, participant_id, gap_from, gap_to) VALUES
			($1, $3, $2, '2026-10-10', '2026-10-14'), ($1, $3, $2, '2026-10-20', '2026-10-24'),
			($4, $3, $5, '2026-10-10', '2026-10-14')`, tenant, pid, meter, otherTenant, otherPid)
	}
	type gap struct{ Tenant, From, To string }
	gaps := func() []gap {
		var rows []struct {
			Tenant string `db:"tenant"`
			From   string `db:"f"`
			To     string `db:"t"`
		}
		require.NoError(t, testDB.DbInstance.Select(&rows, `SELECT tenant, to_char(gap_from, 'YYYY-MM-DD') AS f, to_char(gap_to, 'YYYY-MM-DD') AS t
			FROM base.meteringpoint_gap WHERE metering_point_id = $1 ORDER BY tenant, gap_from`, meter))
		var out []gap
		for _, r := range rows {
			out = append(out, gap{r.Tenant, r.From, r.To})
		}
		return out
	}
	other := gap{otherTenant, "2026-10-10", "2026-10-14"}

	t.Run("change moves the gap, also to another start", func(t *testing.T) {
		reset()
		require.NoError(t, db.ChangeMeteringPointGap(ctx, tenant, pid, meter, d("2026-10-10"), dp("2026-10-08"), dp("2026-10-15")))
		assert.Equal(t, []gap{{tenant, "2026-10-08", "2026-10-15"}, {tenant, "2026-10-20", "2026-10-24"}, other}, gaps())
	})
	t.Run("change to a single day and next to another gap", func(t *testing.T) {
		reset()
		require.NoError(t, db.ChangeMeteringPointGap(ctx, tenant, pid, meter, d("2026-10-10"), dp("2026-10-19"), dp("2026-10-19")))
		assert.Equal(t, []gap{{tenant, "2026-10-19", "2026-10-19"}, {tenant, "2026-10-20", "2026-10-24"}, other}, gaps())
	})
	t.Run("delete removes only that gap", func(t *testing.T) {
		reset()
		require.NoError(t, db.ChangeMeteringPointGap(ctx, tenant, pid, meter, d("2026-10-20"), nil, nil))
		assert.Equal(t, []gap{{tenant, "2026-10-10", "2026-10-14"}, other}, gaps())
	})
	t.Run("unknown gap start, other member, other tenant, other metering point: not found, nothing changed", func(t *testing.T) {
		reset()
		before := gaps()
		for name, call := range map[string]func() error{
			"gapFrom": func() error { return db.ChangeMeteringPointGap(ctx, tenant, pid, meter, d("2026-10-11"), nil, nil) },
			"member": func() error {
				return db.ChangeMeteringPointGap(ctx, tenant, otherPid, meter, d("2026-10-10"), nil, nil)
			},
			"tenant": func() error { return db.ChangeMeteringPointGap(ctx, "TE000999", pid, meter, d("2026-10-10"), nil, nil) },
			"meter":  func() error { return db.ChangeMeteringPointGap(ctx, tenant, pid, meter+"1", d("2026-10-10"), nil, nil) },
			"change": func() error {
				return db.ChangeMeteringPointGap(ctx, tenant, pid, meter, d("2026-10-11"), dp("2026-10-11"), dp("2026-10-12"))
			},
		} {
			assert.ErrorIs(t, call(), ErrGapNotFound, name)
		}
		assert.Equal(t, before, gaps())
	})
	t.Run("the same range of another tenant does not count as overlap and is not touched", func(t *testing.T) {
		reset()
		require.NoError(t, db.ChangeMeteringPointGap(ctx, otherTenant, otherPid, meter, d("2026-10-10"), dp("2026-10-10"), dp("2026-10-30")))
		assert.Equal(t, []gap{{tenant, "2026-10-10", "2026-10-14"}, {tenant, "2026-10-20", "2026-10-24"}, {otherTenant, "2026-10-10", "2026-10-30"}}, gaps())
	})
	t.Run("overlap with another gap (also one day) is invalid, the gap stays as it was", func(t *testing.T) {
		for name, r := range map[string][2]string{
			"inside": {"2026-10-21", "2026-10-22"}, "touching the end": {"2026-10-12", "2026-10-20"},
			"touching the start": {"2026-10-05", "2026-10-20"}, "covering": {"2026-10-01", "2026-10-30"},
		} {
			reset()
			before := gaps()
			assert.ErrorIs(t, db.ChangeMeteringPointGap(ctx, tenant, pid, meter, d("2026-10-10"), dp(r[0]), dp(r[1])), ErrGapOverlap, name)
			assert.Equal(t, before, gaps(), name) // the delete is rolled back
		}
	})
	t.Run("from after to is invalid, the gap stays as it was", func(t *testing.T) {
		reset()
		before := gaps()
		assert.ErrorIs(t, db.ChangeMeteringPointGap(ctx, tenant, pid, meter, d("2026-10-10"), dp("2026-10-15"), dp("2026-10-14")), ErrGapInvalid)
		assert.Equal(t, before, gaps())
		// only one end given: invalid, not a delete
		assert.ErrorIs(t, db.ChangeMeteringPointGap(ctx, tenant, pid, meter, d("2026-10-10"), dp("2026-10-08"), nil), ErrGapInvalid)
		assert.Equal(t, before, gaps())
	})
}

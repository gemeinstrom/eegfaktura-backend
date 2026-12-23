package database

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"at.ourproject/vfeeg-backend/model"
	"github.com/jjeffery/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/DATA-DOG/go-sqlmock"
)

// Findings of the review of platform#310/#311: gaps follow their metering point (move), stay with it (archive), are
// recorded only for an entry that was active, and a change is checked against the entry's active period and serialized.
func TestMeteringPointGapReview(t *testing.T) {
	ctx := context.Background()
	db, err := GetTestDB(ctx, testDB)
	require.NoError(t, err)

	const tenant, otherTenant = "TE000313", "TE000314"
	const pidA, pidB, pidOther = "c3130000-0000-0000-0000-00000000000a", "c3130000-0000-0000-0000-00000000000b", "c3130000-0000-0000-0000-00000000000c"
	exec := func(q string, args ...interface{}) {
		t.Helper()
		_, err := testDB.DbInstance.Exec(q, args...)
		require.NoError(t, err)
	}
	cleanup := func() { exec(`DELETE FROM base.participant WHERE id IN ($1, $2, $3)`, pidA, pidB, pidOther) } // cascades
	cleanup()
	t.Cleanup(cleanup)
	exec(`INSERT INTO base.participant (id, tenant, firstname, lastname, status, "createdBy", "lastModifiedBy")
		VALUES ($1, $2, 'Gap', 'A', 'ACTIVE', 'test', 'test'), ($3, $2, 'Gap', 'B', 'ACTIVE', 'test', 'test'),
		       ($4, $5, 'Gap', 'Other', 'ACTIVE', 'test', 'test')`, pidA, tenant, pidB, pidOther, otherTenant)
	counter := 0
	// newMeter inserts an assigned entry of the participant with the given dates and a gap 10.-14.10.2026
	newMeter := func(participant, status string, activeSince, inactiveSince interface{}) string {
		counter++
		id := fmt.Sprintf("AT00300000000000000000000003130%02d", counter)
		exec(`INSERT INTO base.meteringpoint (metering_point_id, participant_id, tenant, direction, status, process_state,
			"modifiedAt", "modifiedBy", "registeredSince", activesince, inactivesince)
			VALUES ($1, $2, $3, 'CONSUMPTION', $4, 'INACTIVE', now(), 'test', '2026-01-01', $5, $6)`,
			id, participant, tenant, status, activeSince, inactiveSince)
		exec(`INSERT INTO base.metering_partition_factor (metering_point_id, participant_id, tenant, "partFact", "createdBy")
			VALUES ($1, $2, $3, 100, 'test')`, id, participant, tenant)
		exec(`INSERT INTO base.meteringpoint_gap (tenant, metering_point_id, participant_id, gap_from, gap_to)
			VALUES ($1, $3, $2, '2026-10-10', '2026-10-14')`, tenant, participant, id)
		return id
	}
	gapsOf := func(meter string) []string {
		t.Helper()
		var out []string
		require.NoError(t, testDB.DbInstance.Select(&out, `SELECT participant_id || ' ' || to_char(gap_from, 'YYYY-MM-DD') || '..' || to_char(gap_to, 'YYYY-MM-DD')
			FROM base.meteringpoint_gap WHERE metering_point_id = $1 ORDER BY participant_id, gap_from`, meter))
		return out
	}

	t.Run("a move takes the gaps to the new member", func(t *testing.T) {
		meter := newMeter(pidA, "ACTIVE", "2026-01-01", "2999-12-31")
		require.NoError(t, db.MoveMeteringPoint(ctx, tenant, "test", pidA, pidB, meter))
		assert.Equal(t, []string{pidB + " 2026-10-10..2026-10-14"}, gapsOf(meter))
		moved, err := db.FindAllMeteringByTenant(ctx, tenant, pidB, []string{meter})
		require.NoError(t, err)
		require.Len(t, moved, 1)
		assert.Equal(t, []model.MeterGap{{From: civil.DateFor(2026, 10, 10), To: civil.DateFor(2026, 10, 14)}}, moved[0].State.Gaps)
	})
	t.Run("a refused or empty move leaves the gaps", func(t *testing.T) {
		meter := newMeter(pidA, "ACTIVE", "2026-01-01", "2999-12-31")
		assert.Error(t, db.MoveMeteringPoint(ctx, tenant, "test", pidA, pidOther, meter), "member of another tenant")
		require.NoError(t, db.MoveMeteringPoint(ctx, tenant, "test", pidB, pidA, meter)) // not at pidB: changes nothing
		assert.Equal(t, []string{pidA + " 2026-10-10..2026-10-14"}, gapsOf(meter))
	})
	t.Run("archiving keeps the gaps with the member, deleting the member removes them", func(t *testing.T) {
		meter := newMeter(pidB, "ACTIVE", "2026-01-01", "2999-12-31")
		require.NoError(t, db.ArchiveMeteringPoint(ctx, tenant, pidB, meter))
		assert.Equal(t, []string{pidB + " 2026-10-10..2026-10-14"}, gapsOf(meter))
		exec(`DELETE FROM base.participant WHERE id = $1`, pidB)
		assert.Empty(t, gapsOf(meter))
		exec(`INSERT INTO base.participant (id, tenant, firstname, lastname, status, "createdBy", "lastModifiedBy")
			VALUES ($1, $2, 'Gap', 'B', 'ACTIVE', 'test', 'test')`, pidB, tenant)
	})
	t.Run("an entry never active gets no gap, one that was active does", func(t *testing.T) {
		never := newMeter(pidA, "INACTIVE", nil, "2026-10-11") // INIT, revoked with an end date, never active
		was := newMeter(pidA, "INACTIVE", "2026-01-01", "2026-10-11")
		exec(`DELETE FROM base.meteringpoint_gap WHERE metering_point_id IN ($1, $2)`, never, was)
		day := civil.DateFor(2026, 11, 1)
		require.NoError(t, db.MeteringPointsSetStatus(ctx, tenant, model.ACTIVE, nil, []string{never, was}, &day, nil))
		assert.Empty(t, gapsOf(never))
		assert.Equal(t, []string{pidA + " 2026-10-12..2026-10-31"}, gapsOf(was))
	})

	t.Run("a change must not reach into the active period of the entry", func(t *testing.T) {
		// active from 2026-10-01, ended 2026-12-01: gap 10.-14.10.
		ended := newMeter(pidA, "INACTIVE", "2026-10-01", "2026-12-01")
		change := func(from, to string) error {
			f, _ := civil.ParseDate(from)
			e, _ := civil.ParseDate(to)
			return db.ChangeMeteringPointGap(ctx, tenant, pidA, ended, civil.DateFor(2026, 10, 10), &f, &e)
		}
		assert.ErrorIs(t, change("2026-10-01", "2026-10-14"), ErrGapActive, "contains the day of the first activation")
		assert.ErrorIs(t, change("2026-09-20", "2026-10-14"), ErrGapActive)
		assert.ErrorIs(t, change("2026-10-10", "2026-12-01"), ErrGapActive, "reaches the end date")
		assert.Equal(t, []string{pidA + " 2026-10-10..2026-10-14"}, gapsOf(ended), "refused, unchanged")
		require.NoError(t, change("2026-10-02", "2026-11-30"))
		assert.Equal(t, []string{pidA + " 2026-10-02..2026-11-30"}, gapsOf(ended))

		running := newMeter(pidA, "ACTIVE", "2026-10-01", "2999-12-31") // no end date: no upper limit
		f, e := civil.DateFor(2026, 10, 10), civil.DateFor(2027, 3, 1)
		require.NoError(t, db.ChangeMeteringPointGap(ctx, tenant, pidA, running, civil.DateFor(2026, 10, 10), &f, &e))
	})
	t.Run("two changes at the same time cannot both pass the overlap check", func(t *testing.T) {
		meter := newMeter(pidA, "ACTIVE", "2026-01-01", "2999-12-31")
		to := civil.DateFor(2026, 10, 18)
		// repeated: the race is a matter of milliseconds, without the lock it shows within a few rounds
		for round := 0; round < 40; round++ {
			exec(`DELETE FROM base.meteringpoint_gap WHERE metering_point_id = $1`, meter)
			exec(`INSERT INTO base.meteringpoint_gap (tenant, metering_point_id, participant_id, gap_from, gap_to) VALUES
				($1, $3, $2, '2026-10-10', '2026-10-14'), ($1, $3, $2, '2026-10-20', '2026-10-24')`, tenant, pidA, meter)
			// the new ranges overlap but have different starts: without the lock both pass the check and both insert
			results := make([]error, 2)
			var wg sync.WaitGroup
			for i, gapFrom := range []civil.Date{civil.DateFor(2026, 10, 10), civil.DateFor(2026, 10, 20)} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					from := civil.DateFor(2026, 10, 16+i)
					results[i] = db.ChangeMeteringPointGap(ctx, tenant, pidA, meter, gapFrom, &from, &to)
				}()
			}
			wg.Wait()
			require.Len(t, gapsOf(meter), 2, "round %d: one gap moved to 16./17.-18., the other stays", round)
			require.True(t, (results[0] == nil) != (results[1] == nil), "round %d: exactly one succeeds: %v", round, results)
		}
	})
}

// The gaps of a participant are read with the tenant, like the metering points (finding 8c).
func TestGetParticipant_readsGapsOfTheTenantOnly(t *testing.T) {
	dbx, mock := newTxMock(t)
	const pid = "c3100000-0000-0000-0000-000000000001"
	mock.ExpectQuery(`FROM "base"."participant"`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(pid))
	mock.ExpectQuery(`FROM "base"."meteringpoint"`).WillReturnRows(sqlmock.NewRows([]string{"metering_point_id"}).AddRow("AT0020001110000010011111001"))
	mock.ExpectQuery(`FROM "base"."meteringpoint_gap" WHERE \(\("tenant" = \$1\) AND \("participant_id" = \$2\)\)`).
		WithArgs("TE000310", pid).
		WillReturnRows(sqlmock.NewRows([]string{"metering_point_id", "participant_id", "gap_from", "gap_to"}))

	_, err := getParticipant(context.Background(), dbx, "TE000310", pid)

	require.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

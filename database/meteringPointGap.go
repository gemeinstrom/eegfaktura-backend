package database

import (
	"context"
	"database/sql"
	"errors"

	"at.ourproject/vfeeg-backend/model"
	"github.com/doug-martin/goqu/v9"
	"github.com/jjeffery/civil"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	log "github.com/sirupsen/logrus"
)

const TABLE_METERINGPOINT_GAP = "base.meteringpoint_gap"

var (
	// ErrGapNotFound: no gap with that start for the tenant, metering point and member.
	ErrGapNotFound = errors.New("supply gap not found")
	// ErrGapInvalid: only one end of the new range given, or from after to.
	ErrGapInvalid = errors.New("invalid supply gap")
	// ErrGapOverlap: the new range overlaps another gap of the same metering point and member.
	ErrGapOverlap = errors.New("supply gap overlaps another one")
	// ErrGapActive: the new range reaches into a period the entry was active (first activation, end date).
	ErrGapActive = errors.New("supply gap reaches into an active period")
)

// gapRow is a row of base.meteringpoint_gap (without tenant and created_at).
type gapRow struct {
	MeteringPointId string     `db:"metering_point_id"`
	ParticipantId   string     `db:"participant_id"`
	From            civil.Date `db:"gap_from"`
	To              civil.Date `db:"gap_to"`
}

// recordMeteringPointGaps stores the supply gap of a metering point that is set ACTIVE again at the same member
// (platform#310): the days from inactivesince + 1 to the day before the new start, both included.
//
// A gap is recorded only for
//   - the assigned entry (flag 1) that is INACTIVE with a real end date (not 2999-12-31, not NULL) and was active once
//     (activesince set): a moved entry or an entry that was never active (INIT, revoked before the activation) has none;
//   - a real restart date: callers pass no starts where the date is only a fallback (EDA rejection code 156, activation
//     without a date, list entry without From), so nothing is recorded then;
//   - a start later than inactivesince + 1: with several starts (slices of the grid operator's list) the earliest one
//     after inactivesince counts; an activation on the next day leaves no gap.
//
// A gap with the same start is overwritten (the last activation wins). Call it in the transaction of the update,
// before inactivesince is reset. It returns the rows it stored: the caller logs them with logRecordedGaps after the
// commit. It does not take the advisory lock of ChangeMeteringPointGap (a reactivation and a support change at the
// same time are not serialized).
func recordMeteringPointGaps(ctx context.Context, tx sqlx.ExtContext, tenant string, meterIds []string, starts []civil.Date) ([]gapRow, error) {
	if len(meterIds) == 0 || len(starts) == 0 {
		return nil, nil
	}
	days := make([]string, len(starts))
	for i, d := range starts {
		days[i] = d.String()
	}
	var recorded []gapRow
	err := sqlx.SelectContext(ctx, tx, &recorded, `INSERT INTO `+TABLE_METERINGPOINT_GAP+` (tenant, metering_point_id, participant_id, gap_from, gap_to)
		SELECT m.tenant, m.metering_point_id, m.participant_id, m.inactivesince + 1, s.start - 1
		FROM `+TABLE_METERINGPOINT+` m
		CROSS JOIN LATERAL (SELECT min(d) AS start FROM unnest($3::date[]) d WHERE d > m.inactivesince) s
		WHERE m.tenant = $1 AND m.metering_point_id = ANY($2) AND m.flag = $4 AND m.status = $5
		  AND m.activesince IS NOT NULL AND m.inactivesince IS NOT NULL AND m.inactivesince < '2999-12-31' AND m.inactivesince + 1 <= s.start - 1
		ON CONFLICT (tenant, metering_point_id, participant_id, gap_from) DO UPDATE SET gap_to = EXCLUDED.gap_to
		RETURNING metering_point_id, participant_id, gap_from, gap_to`,
		tenant, pq.Array(meterIds), pq.Array(days), model.F_ASSIGNED, model.S_INACTIVE)
	return recorded, err
}

// logRecordedGaps logs the gaps a reactivation recorded, after the transaction committed.
func logRecordedGaps(ctx context.Context, tenant string, rows []gapRow) {
	for _, r := range rows {
		logGap(ctx, "recorded", tenant, r.MeteringPointId, r.ParticipantId, &r.From, &r.To)
	}
}

// logGap logs a change of a supply gap (platform#310/#311) as the event metering.gap.<verb> (recorded, changed,
// deleted); for a deleted gap from is its start and to is nil.
func logGap(ctx context.Context, verb, tenant, meter, participantId string, from, to *civil.Date) {
	fields := log.Fields{"event.action": "metering.gap." + verb, "event.outcome": "success", "tenant": tenant,
		"meteringPointId": meter, "participantId": participantId}
	if from != nil {
		fields["gap.from"] = from.String()
	}
	if to != nil {
		fields["gap.to"] = to.String()
	}
	log.WithContext(ctx).WithFields(fields).Info("supply gap " + verb)
}

// attachMeteringPointGaps sets State.Gaps (ascending) of the metering points from base.meteringpoint_gap with one query;
// where narrows it to the rows of the points (tenant, member or metering point ids).
func attachMeteringPointGaps(ctx context.Context, db sqlx.QueryerContext, points []*model.MeteringPoint, where ...goqu.Expression) error {
	if len(points) == 0 {
		return nil
	}
	stmt, args, err := pgDialect.From(TABLE_METERINGPOINT_GAP).
		Select("metering_point_id", "participant_id", "gap_from", "gap_to").
		Where(where...).Order(goqu.C("gap_from").Asc()).Prepared(true).ToSQL()
	if err != nil {
		return err
	}
	var rows []gapRow
	if err = sqlx.SelectContext(ctx, db, &rows, stmt, args...); err != nil {
		return err
	}
	type key struct{ meter, participant string }
	gaps := map[key][]model.MeterGap{}
	for _, r := range rows {
		k := key{r.MeteringPointId, r.ParticipantId}
		gaps[k] = append(gaps[k], model.MeterGap{From: r.From, To: r.To})
	}
	for _, p := range points {
		if p.State == nil {
			p.State = &model.MeterState{}
		}
		p.State.Gaps = gaps[key{p.MeteringPoint, p.ParticipantId}]
	}
	return nil
}

// ChangeMeteringPointGap changes or deletes the gap that starts at gapFrom (platform#311, support corrects a gap). With
// newFrom and newTo the gap becomes [newFrom, newTo]; without both it is deleted. The primary key contains gap_from, so
// a change is a delete and an insert in one transaction, serialized per tenant, member and metering point (an advisory
// lock) so that two changes cannot both pass the overlap check. ErrGapNotFound: no such gap; ErrGapInvalid: only one of
// newFrom and newTo, or newFrom after newTo; ErrGapActive: the new range contains the day of the first activation
// (activesince) or reaches the end date (inactivesince) of the entry; ErrGapOverlap: the new range overlaps another gap
// of the same tenant, metering point and member (the days are included).
//
// Active periods in between are not known: activesince is the first activation and stays, inactivesince is reset to
// 2999-12-31 by every reactivation, and a restart date is stored only as the end of its gap. So only the two ends above
// are checked; a range moved into the days between two gaps (or after the last gap of an active entry) is support's decision.
// If "Aktiv seit" is later moved past an existing gap, that gap can only be deleted (and recorded again by the next
// reactivation), not changed.
//
// The lock serializes support changes only; recordMeteringPointGaps (a reactivation) does not take it.
func (db *sqlDatabase) ChangeMeteringPointGap(ctx context.Context, tenant, participantId, meter string, gapFrom civil.Date, newFrom, newTo *civil.Date) error {
	err := inTx(ctx, db.db, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
			tenant+"/"+participantId+"/"+meter); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM `+TABLE_METERINGPOINT_GAP+`
			WHERE tenant = $1 AND participant_id = $2 AND metering_point_id = $3 AND gap_from = $4`,
			tenant, participantId, meter, gapFrom.String())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrGapNotFound
		}
		if newFrom == nil && newTo == nil {
			return nil
		}
		if newFrom == nil || newTo == nil || newFrom.After(*newTo) {
			return ErrGapInvalid
		}
		var activeSince, inactiveSince civil.NullDate
		err = tx.QueryRowxContext(ctx, `SELECT activesince, inactivesince FROM `+TABLE_METERINGPOINT+`
			WHERE tenant = $1 AND participant_id = $2 AND metering_point_id = $3`, tenant, participantId, meter).
			Scan(&activeSince, &inactiveSince)
		if err != nil && !errors.Is(err, sql.ErrNoRows) { // no entry: nothing to check against
			return err
		}
		if activeSince.Valid && !newFrom.After(activeSince.Date) ||
			inactiveSince.Valid && inactiveSince.Date.Before(civil.DateFor(2999, 12, 31)) && !newTo.Before(inactiveSince.Date) {
			return ErrGapActive
		}
		var overlaps bool
		if err = tx.GetContext(ctx, &overlaps, `SELECT EXISTS (SELECT 1 FROM `+TABLE_METERINGPOINT_GAP+`
			WHERE tenant = $1 AND participant_id = $2 AND metering_point_id = $3 AND gap_from <= $5 AND gap_to >= $4)`,
			tenant, participantId, meter, newFrom.String(), newTo.String()); err != nil {
			return err
		}
		if overlaps {
			return ErrGapOverlap
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO `+TABLE_METERINGPOINT_GAP+` (tenant, metering_point_id, participant_id, gap_from, gap_to)
			VALUES ($1, $3, $2, $4, $5)`, tenant, participantId, meter, newFrom.String(), newTo.String())
		return err
	})
	if err != nil {
		return err
	}
	if newFrom == nil {
		logGap(ctx, "deleted", tenant, meter, participantId, &gapFrom, nil)
	} else {
		logGap(ctx, "changed", tenant, meter, participantId, newFrom, newTo)
	}
	return nil
}

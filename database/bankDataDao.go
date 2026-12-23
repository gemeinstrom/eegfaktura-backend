package database

import (
	"context"
	"errors"

	"at.ourproject/vfeeg-backend/model"
	"github.com/jjeffery/civil"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"gopkg.in/guregu/null.v4"
)

// "Bankdaten übernehmen" (konzept-bankdaten-plattform-gemeinschaft.md, Tech Design): the bank data of every
// community into its member of the platform community. Built like the bulk change (bulkChangeDao.go): the preview
// reads, apply plans again on the locked state and writes in one transaction.

type BankDataRepository interface {
	BankDataPreview(ctx context.Context, eeg *model.BulkEeg) (*model.BankPlan, error)
	BankDataApply(ctx context.Context, eeg *model.BulkEeg, user string, req *model.BankApplyRequest) (*model.BankApplyResult, error)
}

const (
	// the members of the platform community with their bank account row (the first by id, as the bulk change)
	bankMembersSQL = `SELECT p.id::text AS id, p."participantNumber" AS participant_number, p.firstname, p.lastname,
		b.id::text AS bank_id, b.iban, b.owner, b."bankName" AS bank_name, b.sepa_direct_debit
		FROM base.participant p ` + firstBankAccountJoin + `
		WHERE p.tenant = $1
		ORDER BY p."participantNumber", p.id`
	// the names of their active metering points (current entry, not INACTIVE, as eegDao.go)
	bankMetersSQL = `SELECT participant_id::text AS participant_id, "equipmentName" AS name
		FROM base.meteringpoint WHERE tenant = $1 AND flag = $2 AND status <> 'INACTIVE'
		ORDER BY participant_id, metering_point_id`
	bankCommunitiesSQL = `SELECT tenant, name, "rcNumber", iban, owner, "bankName" AS bank_name FROM base.eeg`
)

func loadBankSnapshot(ctx context.Context, q sqlx.QueryerContext, tenant string) (*model.BankSnapshot, error) {
	s := &model.BankSnapshot{Platform: tenant}
	if err := sqlx.SelectContext(ctx, q, &s.Members, bankMembersSQL, tenant); err != nil {
		return nil, model.ErrBulkChange(err)
	}
	if err := sqlx.SelectContext(ctx, q, &s.Meters, bankMetersSQL, tenant, model.F_ASSIGNED); err != nil {
		return nil, model.ErrBulkChange(err)
	}
	if err := sqlx.SelectContext(ctx, q, &s.Communities, bankCommunitiesSQL); err != nil {
		return nil, model.ErrBulkChange(err)
	}
	return s, nil
}

// BankDataPreview plans without locks and writes nothing, on one read-only snapshot (as BulkPreview).
func (db *sqlDatabase) BankDataPreview(ctx context.Context, eeg *model.BulkEeg) (*model.BankPlan, error) {
	var plan *model.BankPlan
	err := bulkReadTx(ctx, db.db, func(ctx context.Context, tx *sqlx.Tx) error {
		s, err := loadBankSnapshot(ctx, tx, eeg.Tenant)
		if err != nil {
			return err
		}
		plan = model.PlanBankData(s, nil)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// BankDataApply (as BulkApply): statement timeout and deadline → tenant lock (409) → the requested members of the
// platform community FOR UPDATE, all of them there (else 400) → their bank account rows FOR UPDATE → plan on the
// locked state, only the requested rows whose fingerprints still match → write. Any failure rolls back.
func (db *sqlDatabase) BankDataApply(ctx context.Context, eeg *model.BulkEeg, user string, req *model.BankApplyRequest) (*model.BankApplyResult, error) {
	var result *model.BankApplyResult
	err := bulkWriteTx(ctx, db.db, "bank data", func(ctx context.Context, tx *sqlx.Tx) error {
		if err := tryBulkLocks(ctx, tx, eeg.Tenant, "", false); err != nil {
			return err
		}
		if err := lockBankRows(ctx, tx, eeg.Tenant, req); err != nil {
			return err
		}
		s, err := loadBankSnapshot(ctx, tx, eeg.Tenant)
		if err != nil {
			return err
		}
		items := make(map[string]*model.BankApplyItem, len(req.Items))
		for _, it := range req.Items {
			items[it.ParticipantId] = it
		}
		plan := model.PlanBankData(s, func(r *model.BankRow) bool {
			it := items[r.ParticipantId]
			return it != nil && it.ExpectedOld == r.OldValue && it.ExpectedNew == r.NewValue
		})
		result = bankResult(plan, req)
		return writeBankRows(ctx, tx, eeg.Tenant, user, result.Rows)
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// lockBankRows locks the requested members and their bank account rows; a member that is not (or no longer) in
// the community rejects the whole request (ErrBulkStalePreview).
func lockBankRows(ctx context.Context, tx *sqlx.Tx, tenant string, req *model.BankApplyRequest) error {
	ids := make([]string, len(req.Items))
	for i, it := range req.Items {
		ids[i] = it.ParticipantId
	}
	n, err := lockMembers(ctx, tx, tenant, ids, true)
	if err != nil {
		return err
	}
	if n != len(ids) {
		return model.ErrBulkStalePreview(errors.New("Die Vorschau ist veraltet: bitte neu berechnen."))
	}
	return nil
}

// bankResult splits the requested rows into written and skipped: a row that is no longer CHANGED or whose
// fingerprints differ is CHANGED_SINCE_PREVIEW.
func bankResult(plan *model.BankPlan, req *model.BankApplyRequest) *model.BankApplyResult {
	rows := make(map[string]*model.BankRow, len(plan.Rows))
	for _, r := range plan.Rows {
		rows[r.ParticipantId] = r
	}
	res := &model.BankApplyResult{Skipped: []*model.BulkSkip{}, Rows: []*model.BankRow{}}
	for _, it := range req.Items {
		if r := rows[it.ParticipantId]; r != nil && r.Class == model.BulkClassChanged {
			res.Rows = append(res.Rows, r)
			continue
		}
		res.Skipped = append(res.Skipped, &model.BulkSkip{ParticipantId: it.ParticipantId, Reason: model.BulkSkipChanged})
	}
	res.Changed = len(res.Rows)
	return res
}

// writeBankRows writes IBAN, owner and bank name: an UPDATE of the existing bank account rows, a new row for a
// member without one, and "last modified" of the members from the token's user. Direct debit type and mandate of
// an existing row are never written. A new row gets mandate_date NULL (the column default would set the mandate
// date to today) and sepa_direct_debit 'NONE' explicitly: a member created without a choice gets 'NONE' in prod
// through the column default there, which the migrations lack (drift), so the value must not depend on it.
func writeBankRows(ctx context.Context, tx *sqlx.Tx, tenant, user string, rows []*model.BankRow) error {
	if len(rows) == 0 {
		return nil
	}
	var ids, bankIds, ibans, newIds, newIbans []string
	var owners, banks, newOwners, newBanks []null.String
	for _, r := range rows {
		ids = append(ids, r.ParticipantId)
		if r.BankId == "" {
			newIds, newIbans = append(newIds, r.ParticipantId), append(newIbans, r.NewIban)
			newOwners, newBanks = append(newOwners, r.NewOwner), append(newBanks, r.NewBankName)
			continue
		}
		bankIds, ibans = append(bankIds, r.BankId), append(ibans, r.NewIban)
		owners, banks = append(owners, r.NewOwner), append(banks, r.NewBankName)
	}
	exec := func(want int, q string, args ...interface{}) error {
		if want == 0 {
			return nil
		}
		return execExpect(ctx, tx, want, q, args...)
	}
	if err := exec(len(ids), `UPDATE base.participant SET "lastModifiedBy" = $2, "lastModifiedDate" = $3
		WHERE tenant = $4 AND id = ANY($1::uuid[])`, pq.Array(ids), user, civil.Today(), tenant); err != nil {
		return err
	}
	if err := exec(len(bankIds), `UPDATE base.bankaccount b SET iban = u.iban, owner = u.owner, "bankName" = u.bank
		FROM unnest($1::uuid[], $2::text[], $3::text[], $4::text[]) AS u(id, iban, owner, bank)
		WHERE b.id = u.id AND b.participant_id IN (SELECT id FROM base.participant WHERE tenant = $5)`,
		pq.Array(bankIds), pq.Array(ibans), pq.Array(owners), pq.Array(banks), tenant); err != nil {
		return err
	}
	return exec(len(newIds), `INSERT INTO base.bankaccount (participant_id, iban, owner, "bankName", mandate_date,
		sepa_direct_debit) SELECT u.pid, u.iban, u.owner, u.bank, NULL, 'NONE'
		FROM unnest($1::uuid[], $2::text[], $3::text[], $4::text[]) AS u(pid, iban, owner, bank)`,
		pq.Array(newIds), pq.Array(newIbans), pq.Array(newOwners), pq.Array(newBanks))
}

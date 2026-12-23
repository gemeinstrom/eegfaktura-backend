package model

import (
	"strings"

	"gopkg.in/guregu/null.v4"
)

// Planner of "Bankdaten übernehmen" (konzept-bankdaten-plattform-gemeinschaft.md, Fachliche Logik 1–6): it only
// computes, the DAO reads and writes.

// bankMatch is the community of a member, or the reason why there is none.
type bankMatch struct {
	community *BankCommunity
	reason    string
}

type bankIndex struct {
	byTenant map[string][]*BankCommunity
	byRc     map[string][]*BankCommunity
}

func newBankIndex(communities []*BankCommunity) *bankIndex {
	ix := &bankIndex{byTenant: map[string][]*BankCommunity{}, byRc: map[string][]*BankCommunity{}}
	for _, c := range communities {
		ix.byTenant[bankKey(c.Tenant)] = append(ix.byTenant[bankKey(c.Tenant)], c)
		if rc := bankKey(c.RcNumber); rc != "" {
			ix.byRc[rc] = append(ix.byRc[rc], c)
		}
	}
	return ix
}

// lookup: the tenant first, then the RC number; exactly one hit (tenants that differ only in case are ambiguous).
func (ix *bankIndex) lookup(name string) bankMatch {
	hits := ix.byTenant[bankKey(name)]
	if len(hits) == 0 {
		hits = ix.byRc[bankKey(name)]
	}
	switch len(hits) {
	case 0:
		return bankMatch{reason: bankReasonNoCommunity}
	case 1:
		return bankMatch{community: hits[0]}
	}
	return bankMatch{reason: bankReasonAmbiguous}
}

// match resolves the names of a member's active metering points: unnamed ones are ignored; the named ones must all
// give the same result.
func (ix *bankIndex) match(names []string) bankMatch {
	if len(names) == 0 {
		return bankMatch{reason: bankReasonNoMeter}
	}
	var got *bankMatch
	for _, n := range names {
		if strings.TrimSpace(n) == "" {
			continue
		}
		m := ix.lookup(n)
		if got != nil && (got.community != m.community || got.reason != m.reason) {
			return bankMatch{reason: bankReasonMetersDiffer}
		}
		got = &m
	}
	if got == nil {
		return bankMatch{reason: bankReasonNoName}
	}
	return *got
}

// PlanBankData plans the snapshot. keep is nil for the preview; apply passes a filter: a CHANGED row that is not
// kept becomes BulkClassSkipped and is not counted, so the plan describes exactly what apply writes.
func PlanBankData(s *BankSnapshot, keep func(*BankRow) bool) *BankPlan {
	ix := newBankIndex(s.Communities)
	names := map[string][]string{}
	for _, mt := range s.Meters {
		names[mt.ParticipantId] = append(names[mt.ParticipantId], mt.Name.String)
	}
	matches := make([]bankMatch, len(s.Members))
	perCommunity := map[string]int{}
	for i, m := range s.Members {
		matches[i] = ix.match(names[m.Id])
		if c := matches[i].community; c != nil {
			if strings.EqualFold(c.Tenant, s.Platform) {
				matches[i] = bankMatch{reason: bankReasonPlatform}
				continue
			}
			perCommunity[c.Tenant]++
		}
	}
	plan := &BankPlan{Rows: []*BankRow{}}
	for i, m := range s.Members {
		match := matches[i]
		if match.community != nil && perCommunity[match.community.Tenant] > 1 {
			match = bankMatch{reason: bankReasonDuplicate}
		}
		r := planBankRow(m, names[m.Id], match)
		if r.Class == BulkClassChanged && keep != nil && !keep(r) {
			r.Class = BulkClassSkipped
		}
		switch r.Class {
		case BulkClassChanged:
			plan.Counts.Changed++
		case BulkClassUnchangedTarget:
			plan.Counts.Unchanged++
		case bankClassNoAccount:
			plan.Counts.NoAccount++
		case bankClassNotMatchable:
			plan.Counts.NotMatchable++
		}
		plan.Rows = append(plan.Rows, r)
	}
	return plan
}

func planBankRow(m *BankMember, meterNames []string, match bankMatch) *BankRow {
	var shown []string
	for _, n := range meterNames {
		if n = strings.TrimSpace(n); n != "" {
			shown = append(shown, n)
		}
	}
	r := &BankRow{ParticipantId: m.Id, ParticipantNumber: m.Number.String,
		Name:      memberName(m.Firstname, m.Lastname),
		MeterName: strings.Join(shown, ", "), OldText: maskIban(m.Iban.String), Fields: []string{}, Hints: []string{},
		BankId: m.BankId.String}
	c := match.community
	if c == nil {
		r.Class, r.Reason = bankClassNotMatchable, match.reason
		return r
	}
	r.Community = &BulkCommunity{Tenant: c.Tenant, Name: c.Name, RcNumber: c.RcNumber}
	r.NewIban = compactIban(c.Iban.String)
	if r.NewIban == "" || !validIban(r.NewIban) {
		// the community has no (valid) IBAN: nothing changes, owner and bank name neither
		r.Class = bankClassNoAccount
		if r.NewIban != "" {
			r.Reason = bankReasonInvalidIban
		}
		r.NewIban = ""
		return r
	}
	// owner and bank name compared and stored trimmed (as participantDao.trimBankName); an empty one of the community
	// does not overwrite the member's
	r.NewOwner, r.NewBankName = trimNull(m.Owner), trimNull(m.BankName)
	if o := strings.TrimSpace(c.Owner.String); o != "" {
		r.NewOwner = null.StringFrom(o)
	}
	if b := strings.TrimSpace(c.BankName.String); b != "" {
		r.NewBankName = null.StringFrom(b)
	}
	r.NewText = maskIban(r.NewIban)
	if compactIban(m.Iban.String) != r.NewIban {
		r.Fields = append(r.Fields, bankFieldIban)
		if IsDirectDebit(m.DebitType.String) {
			r.Hints = append(r.Hints, bankHintDirectDebit)
		}
	}
	if strings.TrimSpace(m.Owner.String) != r.NewOwner.String {
		r.Fields = append(r.Fields, bankFieldOwner)
	}
	if strings.TrimSpace(m.BankName.String) != r.NewBankName.String {
		r.Fields = append(r.Fields, bankFieldBankName)
	}
	r.OldValue = oldFingerprint(m)
	r.NewValue = fingerprint("new", c.Tenant, r.NewIban, r.NewOwner.String, r.NewBankName.String)
	r.Class = BulkClassUnchangedTarget
	if len(r.Fields) > 0 {
		r.Class = BulkClassChanged
	}
	return r
}

// trimNull trims a value and keeps NULL.
func trimNull(v null.String) null.String {
	if v.Valid {
		v.String = strings.TrimSpace(v.String)
	}
	return v
}

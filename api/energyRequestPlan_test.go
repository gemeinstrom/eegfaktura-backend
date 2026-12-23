package api

import (
	"testing"
	"time"

	"at.ourproject/vfeeg-backend/energyrequest"
	"at.ourproject/vfeeg-backend/model"
	"at.ourproject/vfeeg-backend/util"
	"github.com/jjeffery/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func day(y int, m time.Month, d int) int64 {
	return time.Date(y, m, d, 0, 0, 0, 0, time.Local).UnixMilli()
}

func endOfDay(y int, m time.Month, d int) int64 {
	return util.TruncateToEndOfDay(time.Date(y, m, d, 0, 0, 0, 0, time.Local)).UnixMilli()
}

func planMeter(id string, status model.StatusType, flag model.ProcessFlag, since, until civil.NullDate) *model.MeteringPoint {
	return &model.MeteringPoint{MeteringPoint: id, Status: status,
		State: &model.MeterState{Flag: flag, ActiveSince: since, InactiveSince: until}}
}

func nullDate(y int, m time.Month, d int) civil.NullDate {
	d0 := civil.DateFor(y, m, d)
	return civil.NullDateFrom(&d0)
}

func TestCheckEnergyMeters_staticChecks(t *testing.T) {
	from, to := day(2026, time.June, 1), endOfDay(2026, time.June, 30)
	since, until := nullDate(2026, time.January, 1), nullDate(2999, time.December, 31)
	meters := []*model.MeteringPoint{
		planMeter("archived", model.S_ACTIVE, model.F_DELETED, since, until),
		planMeter("init", model.S_INIT, model.F_ASSIGNED, since, until),
		planMeter("noperiod", model.S_ACTIVE, model.F_ASSIGNED, civil.NullDate{}, until),
		planMeter("ended", model.S_INACTIVE, model.F_ASSIGNED, nullDate(2025, time.January, 1), nullDate(2025, time.December, 31)),
		planMeter("active", model.S_ACTIVE, model.F_ASSIGNED, since, until),
		planMeter("moved", model.S_INACTIVE, model.F_MOVED, nullDate(2026, time.January, 1), nullDate(2026, time.June, 15)),
	}

	checked, candidates := checkEnergyMeters(meters, map[string]energyPeriod{}, from, to)

	reasons := map[string]string{}
	periods := map[string]energyPeriod{}
	for _, c := range checked {
		reasons[c.meter.MeteringPoint] = c.skip
		periods[c.meter.MeteringPoint] = energyPeriod{c.from, c.to}
	}
	assert.Equal(t, 2, candidates)
	assert.Equal(t, energyrequest.ReasonNotAssigned, reasons["archived"])
	assert.Equal(t, energyrequest.ReasonNotRegistered, reasons["init"])
	assert.Equal(t, energyrequest.ReasonNoActivePeriod, reasons["noperiod"])
	assert.Equal(t, energyrequest.ReasonNotActiveInPeriod, reasons["ended"])
	assert.Empty(t, reasons["active"])
	assert.Equal(t, energyPeriod{from, to}, periods["active"])
	// the moved entry of an owner change is requested for its own period
	assert.Empty(t, reasons["moved"])
	assert.Equal(t, energyPeriod{from, endOfDay(2026, time.June, 15)}, periods["moved"])
}

func TestCheckEnergyMeters_ownPeriodOfAMeter(t *testing.T) {
	since, until := nullDate(2026, time.January, 1), nullDate(2999, time.December, 31)
	own := energyPeriod{day(2026, time.March, 1), endOfDay(2026, time.March, 31)}

	checked, candidates := checkEnergyMeters(
		[]*model.MeteringPoint{planMeter("a", model.S_ACTIVE, model.F_ASSIGNED, since, until)},
		map[string]energyPeriod{"a": own}, day(2026, time.June, 1), endOfDay(2026, time.June, 30))

	require.Equal(t, 1, candidates)
	assert.Equal(t, own, energyPeriod{checked[0].from, checked[0].to})
}

func TestPlanEnergyRequests_skipsAndMergesParts(t *testing.T) {
	meter := func(id string, flag model.ProcessFlag) *model.MeteringPoint {
		return planMeter(id, model.S_ACTIVE, flag, civil.NullDate{}, civil.NullDate{})
	}
	oldEntry, newEntry := meter("owner-change", model.F_MOVED), meter("owner-change", model.F_ASSIGNED)
	checked := []energyRequest{
		{meter: meter("skipped", model.F_ASSIGNED), skip: energyrequest.ReasonNotRegistered},
		// the new member's part first: the plan sorts by start, the parts touch (15.06. end, 16.06. start) and merge
		{meter: newEntry, from: day(2026, time.June, 16), to: endOfDay(2026, time.June, 30)},
		{meter: oldEntry, from: day(2026, time.June, 1), to: endOfDay(2026, time.June, 15)},
		{meter: meter("single", model.F_ASSIGNED), from: day(2026, time.June, 1), to: endOfDay(2026, time.June, 30)},
		// a gap of a day between the parts: two requests
		{meter: meter("gap", model.F_ASSIGNED), from: day(2026, time.June, 1), to: endOfDay(2026, time.June, 10)},
		{meter: meter("gap", model.F_ASSIGNED), from: day(2026, time.June, 12), to: endOfDay(2026, time.June, 20)},
	}
	run := energyrequest.NewRun("EC", 0, 0)

	send := planEnergyRequests(checked, energyrequest.Locks{}, run)

	type sent struct {
		meter    string
		from, to int64
		flag     model.ProcessFlag
	}
	var got []sent
	for _, s := range send {
		got = append(got, sent{s.meter.MeteringPoint, s.from, s.to, s.meter.State.Flag})
	}
	assert.Equal(t, []sent{
		// merged over the whole month, sent with the current entry
		{"owner-change", day(2026, time.June, 1), endOfDay(2026, time.June, 30), model.F_ASSIGNED},
		{"single", day(2026, time.June, 1), endOfDay(2026, time.June, 30), model.F_ASSIGNED},
		{"gap", day(2026, time.June, 1), endOfDay(2026, time.June, 10), model.F_ASSIGNED},
		{"gap", day(2026, time.June, 12), endOfDay(2026, time.June, 20), model.F_ASSIGNED},
	}, got)
	require.Len(t, run.Skipped, 1)
	assert.Equal(t, energyrequest.Skipped{MeteringPoint: "skipped", Reason: energyrequest.ReasonNotRegistered}, run.Skipped[0])
	assert.Len(t, run.Meters, 3)
}

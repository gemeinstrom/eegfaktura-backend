package api

import (
	"sort"
	"time"

	"at.ourproject/vfeeg-backend/energyrequest"
	"at.ourproject/vfeeg-backend/model"
	"at.ourproject/vfeeg-backend/util"
)

// energyPeriod is the period of a request, in ms, whole local days.
type energyPeriod struct{ from, to int64 }

// energyRequest is a metering point entry with the period to request; skip is the reason of a static check that
// keeps it out, empty for a candidate.
type energyRequest struct {
	meter    *model.MeteringPoint
	from, to int64
	skip     string
}

// checkEnergyMeters applies the static checks to the metering points: entry state, registration, active period and
// the requested period (periods holds the one of a metering point, the request's own fromDate/toDate otherwise).
// candidates counts the entries left to request.
func checkEnergyMeters(meters []*model.MeteringPoint, periods map[string]energyPeriod, fromDate, toDate int64) (checked []energyRequest, candidates int) {
	for _, m := range meters {
		switch {
		// the old member's entry after an owner change (moved) is requested for its own period too (user
		// decision 2026-10-24: the billing needs all current data); an archived entry is not, also one still
		// in INIT, so its reason never decides over the current entry's
		case m.State.Flag != model.F_ASSIGNED && m.State.Flag != model.F_MOVED:
			checked = append(checked, energyRequest{meter: m, skip: energyrequest.ReasonNotAssigned})
			continue
		case m.Status == model.S_INIT:
			checked = append(checked, energyRequest{meter: m, skip: energyrequest.ReasonNotRegistered})
			continue
		case !m.State.ActiveSince.Valid || !m.State.InactiveSince.Valid:
			checked = append(checked, energyRequest{meter: m, skip: energyrequest.ReasonNoActivePeriod})
			continue
		}

		// whole days in local time, like the request period: inactivesince is the last active day, so it is
		// requested up to its end (before: UTC midnight, which left out the last day)
		since, until := m.State.ActiveSince.Date, m.State.InactiveSince.Date
		_activeSince := time.Date(since.Year(), since.Month(), since.Day(), 0, 0, 0, 0, time.Local).UnixMilli()
		_inactiveSince := util.TruncateToEndOfDay(time.Date(until.Year(), until.Month(), until.Day(), 0, 0, 0, 0, time.Local)).UnixMilli()

		p, ok := periods[m.MeteringPoint]
		if !ok {
			p = energyPeriod{from: fromDate, to: toDate}
		}
		if _activeSince > p.to || _inactiveSince < p.from {
			checked = append(checked, energyRequest{meter: m, skip: energyrequest.ReasonNotActiveInPeriod})
			continue
		}

		from := util.MaxTimeStamp(_activeSince, p.from)
		to := util.MinTimeStamp(_inactiveSince, p.to)
		checked = append(checked, energyRequest{meter: m, from: from, to: to})
		candidates++
	}
	return checked, candidates
}

// planEnergyRequests turns the checked entries into the requests to send and records the skipped and the requested
// ones in run. Skip ranks the reasons of several participations (independent of their order). The lock is checked per
// participation: of an owner change, a part requested within the hour is not sent again.
func planEnergyRequests(checked []energyRequest, locks energyrequest.Locks, run *energyrequest.Run) []energyRequest {
	var free []energyRequest
	for _, c := range checked {
		m := c.meter
		if c.skip != "" {
			run.Skip(m.MeteringPoint, c.skip)
			continue
		}
		if until := locks.Until(m.MeteringPoint, c.from, c.to); until > 0 {
			run.SkipUntil(m.MeteringPoint, energyrequest.ReasonAlreadyRequested, until)
			continue
		}
		free = append(free, c)
	}
	// one request per metering point and merged period: parts of several participations that overlap or touch
	// go out once (day-granular: to is the end or an inactive date of a day). The run records the span (Add merges)
	byMeter := map[string][]energyRequest{}
	var order []string
	for _, c := range free {
		if _, ok := byMeter[c.meter.MeteringPoint]; !ok {
			order = append(order, c.meter.MeteringPoint)
		}
		byMeter[c.meter.MeteringPoint] = append(byMeter[c.meter.MeteringPoint], c)
	}
	var send []energyRequest
	for _, mp := range order {
		parts := byMeter[mp]
		sort.Slice(parts, func(i, j int) bool { return parts[i].from < parts[j].from })
		var merged []energyRequest
		for _, c := range parts {
			n := len(merged)
			if n > 0 && energyrequest.Touch(merged[n-1].to, c.from) {
				merged[n-1].to = max(merged[n-1].to, c.to)
				// sent with the current entry, else the later one (BEG: its grid operator is the receiver)
				if merged[n-1].meter.State.Flag != model.F_ASSIGNED {
					merged[n-1].meter = c.meter
				}
				continue
			}
			merged = append(merged, c)
		}
		for _, c := range merged {
			run.Add(mp, c.from, c.to)
			send = append(send, c)
		}
	}
	return send
}

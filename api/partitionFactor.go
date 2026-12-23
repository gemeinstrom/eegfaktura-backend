package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"at.ourproject/vfeeg-backend/database"
	"at.ourproject/vfeeg-backend/model"
	mqttclient "at.ourproject/vfeeg-backend/mqtt"
	log "github.com/sirupsen/logrus"
)

// assertPartitionFactorMeters checks that every metering point of a partition factor
// change belongs to the caller's community before anything is sent, and takes direction
// and grid operator from the current entry of the stored metering point, never from the
// request (261005-ca4). An owner change leaves a moved entry of the same metering point.
// Used by POST /meteringpoint/changepartitionfactor and POST /master/updatepartfact.
func assertPartitionFactorMeters(ctx context.Context, db database.Database, tenant string, meters []*model.ChangePartitionFactorRequest) error {
	if len(meters) == 0 {
		return nil
	}
	ids := make([]string, 0, len(meters))
	seen := map[string]bool{}
	for _, m := range meters {
		if m == nil { // {"meteringPoints":[null]} (261005-ca6)
			return model.ErrParseJson(errors.New("empty metering point entry"))
		}
		// one process per metering point (platform#297): the same metering point twice would start two processes
		if seen[m.MeteringPoint] {
			return model.ErrParseJson(fmt.Errorf("metering point %s given twice", m.MeteringPoint))
		}
		seen[m.MeteringPoint] = true
		ids = append(ids, m.MeteringPoint)
	}
	own, err := db.FindMeteringByIds(ctx, tenant, ids)
	if err != nil {
		return model.ErrFindMeter(err)
	}
	stored := map[string]*model.MeteringPoint{}
	for _, m := range own {
		if m.State != nil && m.State.Flag == model.F_ASSIGNED {
			stored[m.MeteringPoint] = m
		}
	}
	for _, id := range ids {
		if stored[id] == nil {
			return model.ErrFindMeter(fmt.Errorf("metering point %s not found", id))
		}
	}
	for _, m := range meters {
		m.Direction = stored[m.MeteringPoint].Direction
		m.GridOperatorId = stored[m.MeteringPoint].GridOperatorId
	}
	return nil
}

// sendPartitionFactorChange is the common end of the two partition factor endpoints: it checks the metering points
// (assertPartitionFactorMeters), sends the change to the market partner of an online community and answers okStatus;
// an offline community gets 404.
func sendPartitionFactorChange(w http.ResponseWriter, r *http.Request, db database.Database, tenant string, meters []*model.ChangePartitionFactorRequest, okStatus int) {
	if err := assertPartitionFactorMeters(r.Context(), db, tenant, meters); err != nil {
		respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
		return
	}

	eeg, err := db.GetEegById(r.Context(), tenant)
	if err != nil {
		respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrGetEeg(err))
		return
	}

	if !eeg.Online {
		log.WithContext(r.Context()).WithField("tenant", tenant).Warnf("Offline EEG want to change partitions of %d metering point(s)", len(meters))
		respondWithStatus(w, http.StatusNotFound)
		return
	}
	if err = mqttclient.ChangePartitionFactor(eeg, meters); err != nil {
		log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Errorf("failed to request metering point PRTFACT for %d metering point(s)", len(meters))
		respondWith(r.Context(), w, http.StatusInternalServerError, tenant, err)
		return
	}
	respondWithStatus(w, okStatus)
}

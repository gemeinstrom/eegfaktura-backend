package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"at.ourproject/vfeeg-backend/api/middleware"
	"at.ourproject/vfeeg-backend/database"
	"at.ourproject/vfeeg-backend/energyrequest"
	"at.ourproject/vfeeg-backend/model"
	mqttclient "at.ourproject/vfeeg-backend/mqtt"
	"at.ourproject/vfeeg-backend/util"
	"github.com/gorilla/mux"
	"github.com/jjeffery/civil"
	log "github.com/sirupsen/logrus"
	"gopkg.in/guregu/null.v4"
)

func InitMeteringRouter(r *mux.Router, db database.Database) *mux.Router {
	h := NewMeteringHandler(db)
	s := r.PathPrefix("/meteringpoint").Subrouter()

	s.HandleFunc("/registration-window", middleware.Protect(h.registrationWindow())).Methods("GET")
	s.HandleFunc("/{pid}/update/{mid}", middleware.Protect(h.updateMeteringPoint())).Methods("PUT")
	s.HandleFunc("/v2/{pid}/update/{mid}", middleware.Protect(h.updateMeteringPointPartial())).Methods("PUT")
	s.HandleFunc("/v2/{pid}/updateid/{mid}", middleware.Protect(h.updateMeteringPointId())).Methods("PUT")
	s.HandleFunc("/{pid}/update/{mid}/partfact", middleware.Protect(h.updateMeteringPointPartFact())).Methods("PUT")
	s.HandleFunc("/{spid}/{dpid}/move/{mid}", middleware.Protect(h.moveMeteringPoint())).Methods("PUT")
	s.HandleFunc("/{pid}/remove/{mid}", middleware.Protect(h.removeMeteringPoint())).Methods("DELETE")
	s.HandleFunc("/{pid}/archive/{mid}", middleware.Protect(h.archiveMeteringPoint())).Methods("PUT")
	s.HandleFunc("/{pid}/create", middleware.Protect(h.createMeteringPoint())).Methods("PUT")
	s.HandleFunc("/{pid}/register", middleware.Protect(h.registerMeteringPoint())).Methods("POST")
	s.HandleFunc("/{pid}/revokemeters", middleware.Protect(h.requestRevokeMeteringPoint())).Methods("POST")
	s.HandleFunc("/syncenergy", middleware.Protect(h.requestMeteringPointValues())).Methods("POST")
	s.HandleFunc("/changepartitionfactor", middleware.Protect(h.requestChangePartitionFactor())).Methods("POST")

	return r
}

type MeteringHandler struct {
	db database.Database
}

func NewMeteringHandler(db database.Database) *MeteringHandler {
	return &MeteringHandler{db: db}
}

func (h *MeteringHandler) createMeteringPoint() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {
		vars := mux.Vars(r)
		participantId := vars["pid"]

		var m model.MeteringPoint
		err := json.NewDecoder(r.Body).Decode(&m)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrParseJson(err))
			return
		}
		eeg, err := h.db.GetEegById(r.Context(), tenant)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrGetEeg(err))
			return
		}
		day := today()
		// Online EEG (platform#272): the requested date („Aktiv ab“) is kept, today without one as before. A date
		// after the window is rejected before the meter is saved.
		if m.Status != model.S_ACTIVE {
			if !eeg.Online {
				m.RegisteredSince = civil.Today()
			} else if m.RegisteredSince.IsZero() {
				m.RegisteredSince = day
			} else if err = checkRequestedDate(m.MeteringPoint, m.RegisteredSince, day); err != nil {
				respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
				return
			}
		}

		// A registration is sent below for a NEW meter (empty becomes NEW on insert) of an active member of an
		// online EEG. Its mode and start date are checked before the meter is saved; elsewhere the mode is ignored.
		var from int64
		send := false
		if eeg.Online && (m.ProcessState == "" || m.ProcessState == model.NEW) {
			participant, err := h.db.QueryParticipant(r.Context(), tenant, participantId)
			if err != nil {
				log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to register metering point. Cannot find appropriate participant.")
				respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
				return
			}
			if participant.Status == model.ACTIVE {
				if err = checkActivationMode(m.ActivationMode); err != nil {
					respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
					return
				}
				if from, err = registrationStart(&m, participant, day); err != nil {
					respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
					return
				}
				send = true
			}
		}

		m.ModifiedAt = civil.Now()
		m.ModifiedBy = null.StringFrom(claims.Username)

		err = h.db.RegisterMeteringPoint(r.Context(), tenant, claims.Username, participantId, &m)
		if err != nil {
			// already at this member (platform#247) or active at another member: 409 with the code and a German
			// text instead of 1111; a user error, so a warning in the log, not an error
			var ve *model.VfeegError
			if errors.As(err, &ve) && (ve.Code == model.ErrMeterExistsAtParticipant(nil).Code ||
				ve.Code == model.ErrMeterActiveAtOtherParticipant(nil).Code) {
				log.WithContext(r.Context()).WithField("tenant", tenant).WithField("code", ve.Code).
					Warn("metering point already at this or another member")
				respondWithUserText(w, http.StatusConflict, ve)
				return
			}
			log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to register metering point.")
			respondWithHttpError(w, http.StatusBadRequest, BadProcessError(codeRegisterMeteringPoint, err.Error()))
			return
		}

		if send {
			log.WithContext(r.Context()).WithField("tenant", tenant).Infof("register Meter:  %s ", m.MeteringPoint)
			if err = edaRegisterMeteringpoint(eeg, &m, &from); err != nil {
				respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
				return
			}
		}
		respondWithJSON(w, http.StatusCreated, m)
	}
}

func (h *MeteringHandler) updateMeteringPoint() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {
		vars := mux.Vars(r)
		participantId := vars["pid"]
		meterId := vars["mid"]

		m := model.MeteringPoint{}
		err := json.NewDecoder(r.Body).Decode(&m)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrParseJson(err))
			return
		}
		var activeSince *civil.NullDate
		if m.State != nil {
			activeSince = &m.State.ActiveSince
		}
		stored, online, err := h.checkMeterSave(r.Context(), tenant, participantId, meterId, &m.RegisteredSince, activeSince)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
			return
		}

		m.ModifiedAt = civil.Now()
		m.ModifiedBy = null.StringFrom(claims.Username)
		err = h.db.UpdateMeteringPoint(r.Context(), tenant, claims.Username, participantId, meterId, online, &m)
		if err != nil {
			log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to update metering point.")
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
			return
		}
		// a dropped activeSince was not written: answer the stored one (e.g. of an earlier participation)
		if stored != nil && stored.Status != model.S_ACTIVE && m.State != nil && stored.State != nil {
			m.State.ActiveSince = stored.State.ActiveSince
		}
		// the gaps are not part of the update: answer the stored ones, not what the client sent
		if m.State != nil {
			m.State.Gaps = nil
			if stored != nil && stored.State != nil { // read before the update, which does not write gaps
				m.State.Gaps = stored.State.Gaps
			} else if now, err := h.db.FindAllMeteringByTenant(r.Context(), tenant, participantId, []string{meterId}); err != nil {
				log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Warn("supply gaps not read after the update.")
			} else if len(now) == 1 && now[0].State != nil {
				m.State.Gaps = now[0].State.Gaps
			}
		}
		respondWithJSON(w, http.StatusAccepted, m)
	}
}

func (h *MeteringHandler) updateMeteringPointPartial() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {
		vars := mux.Vars(r)
		pId := vars["pid"]
		mId := vars["mid"]

		var v map[string]interface{}
		err := json.NewDecoder(r.Body).Decode(&v)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrParseJson(err))
			return
		}

		name, ok := v["path"].(string)
		if !ok {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrUpdateMeter(errors.New("missing path")))
			return
		}
		// Resolve the client-supplied field name to a real, updatable column;
		// reject anything unknown so it can never reach the SQL builder verbatim.
		column, ok := model.AllowedUpdateColumn(model.MeteringPoint{}, name)
		// The grid operator is derived from the metering point number (platform#107).
		if column == "grid_operator_id" || column == "grid_operator_name" {
			ok = false
		}
		if !ok {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrUpdateMeter(errors.New("field not updatable")))
			return
		}
		value := v["value"]
		if column == "registeredSince" {
			// no date (e.g. null) compares as the zero date, i.e. as a change; the database rejects what is no date
			s, _ := value.(string)
			registeredSince, _ := civil.ParseDate(s)
			if _, _, err := h.checkMeterSave(r.Context(), tenant, pId, mId, &registeredSince, nil); err != nil {
				respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
				return
			}
		}

		if err := h.db.UpdateMeteringPointPartial(r.Context(), tenant, claims.Username, pId, mId, map[string]interface{}{column: value}); err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrUpdateMeter(err))
			return
		}

		updatedMeter, err := h.db.FindAssignedMeteringById(r.Context(), tenant, mId)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrUpdateMeter(err))
			return
		}
		respondWithJSON(w, http.StatusAccepted, updatedMeter)
	}
}

func (h *MeteringHandler) updateMeteringPointId() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {
		vars := mux.Vars(r)
		pId := vars["pid"]
		mId := vars["mid"]

		var v map[string]interface{}
		err := json.NewDecoder(r.Body).Decode(&v)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrParseJson(err))
			return
		}

		value, ok := v["newId"].(string)
		if !ok || value == "" {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrUpdateMeter(errors.New("newId is missing")))
			return
		}

		if err := h.db.UpdateMeteringPointPartial(r.Context(), tenant, claims.Username, pId, mId, map[string]interface{}{"metering_point_id": value}); err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrUpdateMeter(err))
			return
		}

		updatedMeter, err := h.db.FindAssignedMeteringById(r.Context(), tenant, value)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrUpdateMeter(err))
			return
		}
		respondWithJSON(w, http.StatusAccepted, updatedMeter)
	}
}

func (h *MeteringHandler) updateMeteringPointPartFact() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {
		vars := mux.Vars(r)
		participantId := vars["pid"]
		meterId := vars["mid"]

		pf := struct {
			PartFact int `json:"partFact"`
		}{}
		err := json.NewDecoder(r.Body).Decode(&pf)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrParseJson(err))
			return
		}

		ms, err := h.db.FindAllMeteringByTenant(r.Context(), tenant, participantId, []string{meterId})
		if err != nil {
			log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to update metering point partition factor.")
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
			return
		}

		var meters []model.Meter
		for _, m := range ms {
			meters = append(meters, model.Meter{
				MeteringPoint: m.MeteringPoint,
				Direction:     m.Direction,
				PartFact:      pf.PartFact,
			})
		}

		if len(meters) == 1 {
			err = h.db.MeteringPointChangePartFactor(r.Context(), tenant, participantId, meters)
			if err != nil {
				log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to update metering point partition factor.")
				respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
				return
			}
			ms[0].PartFact = pf.PartFact
			respondWithJSON(w, http.StatusAccepted, ms[0])
		} else {
			log.WithContext(r.Context()).WithField("tenant", tenant).Errorf("failed to update metering point partition factor. Err: No PRTFACT specified for %s", meterId)
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, &model.VfeegError{Code: 999, Err: errors.New(fmt.Sprintf("No metering factor found N:%d", len(meters)))})
		}
	}
}

func (h *MeteringHandler) moveMeteringPoint() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {
		vars := mux.Vars(r)
		sParticipantId := vars["spid"]
		dParticipantId := vars["dpid"]
		meterId := vars["mid"]

		m := model.MeteringPoint{}
		err := json.NewDecoder(r.Body).Decode(&m)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrParseJson(err))
			return
		}

		m.ModifiedAt = civil.Now()
		m.ModifiedBy = null.StringFrom(claims.Username)
		err = h.db.MoveMeteringPoint(r.Context(), tenant, claims.Username, sParticipantId, dParticipantId, meterId)
		if err != nil {
			log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to move metering point.")
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
			return
		}
		respondWithJSON(w, http.StatusAccepted, m)
	}
}

type registerMeterRequestType struct {
	MeteringPoint  string                 `json:"meteringPoint"`
	Direction      model.DirectionType    `json:"direction"`
	From           int64                  `json:"from"`
	To             int64                  `json:"to"`
	ActivationMode model.RegistrationMode `json:"activationMode,omitempty"`
}

// registerMeteringPoint activates existing meter at the net operator
//
// Here the registration only perform an online EDA communication
func (h *MeteringHandler) registerMeteringPoint() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {
		vars := mux.Vars(r)
		participantId := vars["pid"]

		request := registerMeterRequestType{}
		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to register metering point")
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrParseJson(err))
			return
		}

		eeg, err := h.db.GetEegById(r.Context(), tenant)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrGetEeg(err))
			return
		}
		// only an online EEG sends a registration; elsewhere the mode is ignored
		if eeg.Online {
			if err = checkActivationMode(request.ActivationMode); err != nil {
				respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
				return
			}
		}
		participant, err := h.db.QueryParticipant(r.Context(), tenant, participantId)
		if err != nil {
			log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to register metering point.")
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
			return
		}

		// Check Meter available in Participant
		meter := meterOf(participant, request.MeteringPoint)
		if meter == nil {
			respondWith(r.Context(), w, http.StatusNotFound, tenant,
				model.ErrFindMeter(fmt.Errorf("metering point %s not found at participant %s", request.MeteringPoint, participantId)))
			return
		}

		// online EEG: `from` (ms, > 0) is the requested date („Aktiv ab“, platform#272); it is checked like a save
		// (no other day while a registration runs) and stored in registeredSince before the registration is sent.
		// Without it the stored date applies.
		var from int64
		if eeg.Online {
			if _, err = mqttclient.ReceiverFor(eeg, meter); err != nil {
				respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
				return
			}
			day := today()
			if request.From > 0 {
				requested := util.DayInVienna(time.UnixMilli(request.From))
				if err = meterSaveRules(eeg, meter, &requested, nil, day); err != nil {
					respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
					return
				}
				if err = checkRequestedDate(meter.MeteringPoint, requested, day); err != nil {
					respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
					return
				}
				meter.RegisteredSince = requested
			}
			if from, err = registrationStart(meter, participant, day); err != nil {
				respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
				return
			}
			if request.From > 0 {
				if err = h.db.UpdateMeteringPointPartial(r.Context(), tenant, claims.Username, participantId, meter.MeteringPoint,
					map[string]interface{}{"registeredSince": meter.RegisteredSince}); err != nil {
					respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrUpdateMeter(err))
					return
				}
			}
		}

		if err = edaRegisterMeteringpoint(eeg, meter, &from); err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
			return
		}

		log.WithContext(r.Context()).WithField("tenant", tenant).Infof("register metering point. PID: %s, meter: %s", participantId, request.MeteringPoint)
		respondWithJSON(w, http.StatusCreated, participant)
	}
}

func (h *MeteringHandler) requestMeteringPointValues() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {

		request := struct {
			MeteringPoints []struct {
				Meter     string              `json:"meter"`
				Direction model.DirectionType `json:"direction"`
				// optional period of this metering point (ms); the period of the request applies without it
				From *int64 `json:"from"`
				To   *int64 `json:"to"`
			} `json:"meteringPoints"`
			From int64 `json:"from"`
			To   int64 `json:"to"`
			// metering points web found complete: recorded as skipped (COMPLETE), not requested
			Complete []string `json:"complete"`
		}{}
		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrParseJson(err))
			return
		}

		eeg, err := h.db.GetEegById(r.Context(), tenant)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrGetEeg(err))
			return
		}

		fromDate := util.TruncateToStartOfDay(time.UnixMilli(request.From)).UnixMilli()
		toDate := util.TruncateToEndOfDay(time.UnixMilli(request.To)).UnixMilli()

		periods := map[string]energyPeriod{}
		var meters []string
		perMeter := false
		for _, m := range request.MeteringPoints {
			meters = append(meters, m.Meter)
			perMeter = perMeter || m.From != nil || m.To != nil
			p := energyPeriod{from: fromDate, to: toDate}
			if m.From != nil {
				p.from = util.TruncateToStartOfDay(time.UnixMilli(*m.From)).UnixMilli()
			}
			if m.To != nil {
				p.to = util.TruncateToEndOfDay(time.UnixMilli(*m.To)).UnixMilli()
			}
			if q, ok := periods[m.Meter]; ok {
				p = energyPeriod{from: min(p.from, q.from), to: max(p.to, q.to)}
			}
			periods[m.Meter] = p
		}

		// a request where web found every metering point complete has only complete
		if meters == nil && len(request.Complete) == 0 {
			log.WithContext(r.Context()).WithField("tenant", tenant).Errorf("Request meter values - no Meter selected")
			respondWith(r.Context(), w, http.StatusInternalServerError, tenant, model.Wrap(errors.New("no Meter selected"), 3100))
			return
		}

		if eeg.Online {
			var errorList []string
			requested := append(append([]string{}, meters...), request.Complete...)
			// no ids would find every metering point of the tenant
			var found []*model.MeteringPoint
			if len(meters) > 0 {
				found, err = h.db.FindMeteringByIds(r.Context(), tenant, meters)
			}
			meters := found
			if err != nil {
				log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to request metering point values.")
				respondWith(r.Context(), w, http.StatusInternalServerError, tenant, err)
				return
			}
			// platform#173: record the run (requested and skipped metering points) before sending, so the answers
			// can be summarised
			run := energyrequest.NewRun(eeg.CommunityId, fromDate, toDate)
			// meteringPoints wins: a metering point listed there too is requested, locked or skipped for its own reason
			for _, c := range request.Complete {
				if _, listed := periods[c]; !listed {
					run.Skip(c, energyrequest.ReasonComplete)
				}
			}
			// the static checks first: the lock is taken and the rows are read only when a metering point is left
			checked, candidates := checkEnergyMeters(meters, periods, fromDate, toDate)
			// lock: a metering point requested in the last hour for an overlapping period and not rejected is
			// skipped. Lock check and saving the run are serialised per tenant.
			unlock := func() {}
			locks := energyrequest.Locks{}
			if candidates > 0 {
				unlock = energyrequest.LockTenant(tenant)
				lockRows, lockTenants, err := h.db.EnergyRequestCommunity(r.Context(), tenant)
				if err != nil {
					unlock()
					log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to request metering point values.")
					respondWith(r.Context(), w, http.StatusInternalServerError, tenant, err)
					return
				}
				locks = energyrequest.NewLocks(lockRows, tenant, lockTenants, time.Now())
			}
			send := planEnergyRequests(checked, locks, run)
			if perMeter || request.From == 0 {
				run.FitPeriod() // the summary shows the period actually requested
			}
			// the run is stored before sending, so every answer comes after it; a failed send is taken out again below.
			// Detached: a client that gives up after the lock check must not leave the run unstored
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
			runRowId, err := energyrequest.Save(ctx, h.db, tenant, requested, run)
			cancel()
			unlock()
			if err != nil {
				log.WithContext(ctx).WithField("tenant", tenant).WithError(err).Error("failed to request metering point values: cannot save run")
				respondWith(r.Context(), w, http.StatusInternalServerError, tenant, model.ErrRequestEnergyData(err))
				return
			}

			var sent []energyrequest.MeterRange
			for _, s := range send {
				m, from, to := s.meter, s.from, s.to
				if err = mqttclient.RequestingEnergyData(eeg, m, from, to); err != nil {
					log.WithContext(ctx).WithField("tenant", tenant).Errorf("request Metering values %s (%s - %s)", m.MeteringPoint,
						time.UnixMilli(from).String(), time.UnixMilli(to).String())
					errorList = append(errorList, fmt.Sprintf("%s: %s", m.MeteringPoint, err.Error()))
				} else {
					sent = append(sent, energyrequest.MeterRange{MeteringPoint: m.MeteringPoint, From: from, To: to})
				}
			}
			if errorList != nil && len(errorList) > 0 {
				// only what was sent stays in the run: the rest is not locked, not summarised. Detached: a client that
				// gives up must not leave unsent metering points locked
				ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
				energyrequest.KeepSent(ctx, h.db, runRowId, run, sent)
				cancel()
				log.WithContext(ctx).WithField("tenant", tenant).Errorf("failed to request metering point values. Err: %v", errorList)
				respondWith(r.Context(), w, http.StatusInternalServerError, tenant, model.ErrRequestEnergyData(errors.New(strings.Join(errorList, "; "))))
				return
			}
			// the metering points requested from the grid operator and the skipped ones with their reason
			respondWithJSON(w, http.StatusOK, struct {
				Requested int                     `json:"requested"`
				Skipped   []energyrequest.Skipped `json:"skipped"`
			}{Requested: len(run.Meters), Skipped: run.Skipped})
			return
		}
		respondWithStatus(w, http.StatusNoContent)
	}
}

func (h *MeteringHandler) requestRevokeMeteringPoint() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {
		vars := mux.Vars(r)
		participantId := vars["pid"]
		log.WithContext(r.Context()).WithField("tenant", tenant).Infof("Revoke meteringpoint in participant %s", participantId)

		request := struct {
			MeteringPoints []struct {
				Meter     string              `json:"meter"`
				Direction model.DirectionType `json:"direction"`
				ConsentId string              `json:"consentId"`
			} `json:"meteringPoints"`
			From   int64  `json:"from"`
			Reason string `json:"reason"`
		}{}
		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrParseJson(err))
			return
		}
		reason, rerr := revokeReason(request.Reason)
		if rerr != nil {
			rejectRevoke(r.Context(), w, tenant, rerr)
			return
		}
		// without "from" the consent end was 01.01.1970 (time.UnixMilli(0)) and went out like that
		if request.From <= 0 {
			rejectRevoke(r.Context(), w, tenant, model.ErrRevokeConsentEnd(errors.New("Das Ende der Datenfreigabe fehlt.")))
			return
		}

		eeg, err := h.db.GetEegById(r.Context(), tenant)
		if err != nil {
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrGetEeg(err))
			return
		}
		participant, err := h.db.QueryParticipant(r.Context(), tenant, participantId)
		if err != nil {
			log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to revoke metering point.")
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
			return
		}

		fromDate := util.TruncateToStartOfDay(time.UnixMilli(request.From)).UnixMilli()

		var meters []string
		for _, m := range request.MeteringPoints {
			meters = append(meters, m.Meter)
		}

		if meters == nil {
			rejectRevoke(r.Context(), w, tenant, model.ErrRevokeRequest(errors.New("Es ist kein Zählpunkt ausgewählt.")))
			return
		}

		log.WithContext(r.Context()).WithField("tenant", tenant).Infof("revoke Metering %v (%s)", meters, time.UnixMilli(fromDate).String())
		// every metering point must belong to the member of the path; an unknown one gets the same answer as one of
		// another member (before, any metering point of the community was revoked under any member)
		owned, err := h.db.FindAllMeteringByTenant(r.Context(), tenant, participantId, meters)
		if err != nil {
			respondWith(r.Context(), w, http.StatusInternalServerError, tenant, err)
			return
		}
		for _, m := range meters {
			if !slices.ContainsFunc(owned, func(o *model.MeteringPoint) bool { return o.MeteringPoint == m }) {
				rejectRevoke(r.Context(), w, tenant, model.ErrRevokeRequest(errors.New("Mindestens ein Zählpunkt gehört nicht zu diesem Mitglied.")))
				return
			}
		}

		if eeg.Online {
			errorList := []string{}
			active, err := h.db.FindActiveMeteringByIds(r.Context(), tenant, meters)
			if err != nil {
				respondWith(r.Context(), w, http.StatusInternalServerError, tenant, err)
				return
			}
			// only the member's own active entries are sent: after an owner change the active entry is the other
			// member's consent. If any requested metering point has none, nothing is sent and the request is refused,
			// so the user is not told that a revoke went out when it did not.
			var own []*model.MeteringPoint
			for _, m := range active {
				if strings.EqualFold(m.ParticipantId, participantId) {
					own = append(own, m)
				}
			}
			for _, id := range meters {
				if !slices.ContainsFunc(own, func(o *model.MeteringPoint) bool { return o.MeteringPoint == id }) {
					rejectRevoke(r.Context(), w, tenant, model.ErrRevokeNotActive(errors.New("Mindestens ein Zählpunkt hat keine aktive Datenfreigabe dieses Mitglieds.")))
					return
				}
			}
			// every receiver is known before the first send, so a missing grid operator cannot leave a partial revoke
			for _, m := range own {
				if _, err := mqttclient.ReceiverFor(eeg, m); err != nil {
					rejectRevoke(r.Context(), w, tenant, model.ErrRevokeRequest(fmt.Errorf("Für den Zählpunkt %s ist kein Netzbetreiber hinterlegt.", m.MeteringPoint)))
					return
				}
			}
			for _, m := range own {
				if err = mqttclient.RevokeMeteringPoint(eeg, m, fromDate, reason); err != nil {
					log.WithContext(r.Context()).WithField("tenant", tenant).Errorf("request revoke Metering %s (%d)", m.MeteringPoint, fromDate)
					errorList = append(errorList, fmt.Sprintf("%s: %s", m.MeteringPoint, err.Error()))
				}
			}
			if errorList != nil && len(errorList) > 0 {
				log.WithContext(r.Context()).WithField("tenant", tenant).Errorf("failed to revoke metering point. Err: %v", errorList)
				respondWith(r.Context(), w, http.StatusInternalServerError, tenant, model.ErrRevokeMeter(errors.New(strings.Join(errorList, "; "))))
				return
			}
		}
		respondWithJSON(w, http.StatusCreated, participant)
	}
}

// maxRevokeReason is the length of ProcessDirectory/Reason in the CMRevoke schema (eda-xp CMRevoke_01p10.xsd).
const maxRevokeReason = 50

// revokeReason cleans the optional reason of a revoke like a mail subject (mailtemplate.SanitizeSubject): control
// characters (also line breaks and tabs) become a space, format characters and characters XML 1.0 does not allow are
// dropped, runs of white space become one space, the ends are trimmed (as eda-xp's RevokeReason). Empty
// means none. A longer reason is refused rather than cut, so the grid operator never gets a text the user did not write.
func revokeReason(raw string) (*string, *model.VfeegError) {
	reason := strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r):
			return ' '
		case unicode.Is(unicode.Cf, r) || !xmlChar(r):
			return -1 // format characters (U+200B, U+FEFF, U+202E …) and what XML 1.0 does not allow are dropped
		}
		return r
	}, raw)), " ")
	if reason == "" {
		return nil, nil
	}
	if utf8.RuneCountInString(reason) > maxRevokeReason {
		return nil, model.ErrRevokeReason(fmt.Errorf("Die Begründung ist zu lang (höchstens %d Zeichen).", maxRevokeReason))
	}
	return &reason, nil
}

// xmlChar reports whether XML 1.0 allows the character (Char production); eda-xp drops the same ones.
func xmlChar(r rune) bool {
	return r == 0x9 || r == 0xA || r == 0xD || (r >= 0x20 && r <= 0xD7FF) || (r >= 0xE000 && r <= 0xFFFD) ||
		(r >= 0x10000 && r <= 0x10FFFF)
}

// rejectRevoke answers a revoke request with invalid input: 400, logged once at warn (the input itself is not logged).
func rejectRevoke(ctx context.Context, w http.ResponseWriter, tenant string, e *model.VfeegError) {
	log.WithContext(ctx).WithField("tenant", tenant).WithField("code", e.Code).Warn("revoke refused: " + e.Error())
	respondWithUserText(w, http.StatusBadRequest, e)
}

func (h *MeteringHandler) removeMeteringPoint() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {
		vars := mux.Vars(r)
		participantId := vars["pid"]
		meterId := vars["mid"]

		err := h.db.RemoveMeteringPoint(r.Context(), tenant, participantId, meterId)
		if err != nil {
			log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to remove metering point.")
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
			return
		}
		respondWithJSON(w, http.StatusAccepted, map[string]interface{}{"meteringpoint": meterId})
	}
}

func (h *MeteringHandler) archiveMeteringPoint() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {
		vars := mux.Vars(r)
		meterId := vars["mid"]
		participantId := vars["pid"]

		err := h.db.ArchiveMeteringPoint(r.Context(), tenant, participantId, meterId)
		if err != nil {
			log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to archive metering point.")
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, err)
			return
		}
		respondWithJSON(w, http.StatusAccepted, map[string]interface{}{"meteringpoint": meterId})
	}
}

func (h *MeteringHandler) requestChangePartitionFactor() middleware.JWTHandlerFunc {
	return func(w http.ResponseWriter, r *http.Request, claims *middleware.PlatformClaims, tenant string) {
		var request struct {
			MeteringPoints []*model.ChangePartitionFactorRequest `json:"meteringPoints"`
		}
		err := json.NewDecoder(r.Body).Decode(&request)
		if err != nil {
			log.WithContext(r.Context()).WithField("tenant", tenant).WithError(err).Error("failed to request metering point PRTFACT")
			respondWith(r.Context(), w, http.StatusBadRequest, tenant, model.ErrParseJson(err))
			return
		}

		sendPartitionFactorChange(w, r, h.db, tenant, request.MeteringPoints, http.StatusNoContent)
	}
}

// offlineRegistrationUnsupported is the answer to activationMode OFFLINE (decision 2026-10-30).
const offlineRegistrationUnsupported = "Offline-Registrierung wird von den Netzbetreibern nicht mehr unterstützt"

// checkActivationMode accepts a missing activationMode and ONLINE (both register online).
// OFFLINE and any other value are rejected. Callers check only where a registration would be sent (online EEG),
// before they write or send anything.
func checkActivationMode(mode model.RegistrationMode) error {
	switch mode {
	case "", model.ONLINE:
		return nil
	case model.OFFLINE:
		return model.ErrOfflineRegistrationUnsupported(errors.New(offlineRegistrationUnsupported))
	default:
		return model.ErrUnknownActivationMode(fmt.Errorf("unknown activationMode %q", mode))
	}
}

// edaRegisterMeteringpoint sends the online registration (ANFORDERUNG_ECON) for an online EEG.
func edaRegisterMeteringpoint(eeg *model.Eeg, meter *model.MeteringPoint, from *int64) error {
	if eeg.Online && meter != nil {
		return mqttclient.RegistrationForParticipation(eeg, meter, from)
	}
	return nil
}

package eda

import (
	"testing"

	"at.ourproject/vfeeg-backend/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An abort (ABBRUCH_ECON/ABBRUCH_ECOF) is a notification as eda-xp sends it: community id and responseData with the
// metering point and the code, no meter and no meterList (261205-mm4, eda-xp#80). It comes after consent with 203
// (consent withdrawn) or 204 (no stable communication possible) and is treated per metering point as a rejection:
// 203 rejects, 204 is one of the invalid codes.
func TestRegistrationAbort_treatedLikeARejectionPerMeteringPoint(t *testing.T) {
	const tenant = "TE000261"
	const ecId = "AT00300000000TC000261000000000001"
	const withdrawn, noComm, other = "AT0030000000000000000000000261001", "AT0030000000000000000000000261002", "AT0030000000000000000000000261003"

	tests := []struct {
		name     string
		code     model.EbMsMessageType
		protocol model.EdaProtocol
	}{
		{"ABBRUCH_ECON", model.EBMS_ONLINE_REG_ABORT, model.EC_REQ_ONL},
		{"ABBRUCH_ECOF", model.EBMS_OFFLINE_REG_ABORT, model.EC_REQ_OFF},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			insertCommunity(t, tenant, ecId, meteringPointRow{withdrawn, "INIT", "PENDING"},
				meteringPointRow{noComm, "INIT", "PENDING"}, meteringPointRow{other, "INIT", "PENDING"})

			msg := handleEcReqOnl(t, tenant, ecId, tt.code, tt.protocol, withdrawn+":203", noComm+":204")

			got := meteringPointOf(t, tenant, withdrawn)
			assert.Equal(t, string(model.REJECTED), got.State)
			require.NotNil(t, got.Code)
			assert.Equal(t, int16(203), *got.Code)
			got = meteringPointOf(t, tenant, noComm)
			assert.Equal(t, string(model.INVALID), got.State)
			require.NotNil(t, got.Code)
			assert.Equal(t, int16(204), *got.Code)
			assert.Equal(t, string(model.PENDING), meteringPointOf(t, tenant, other).State, "a metering point the abort does not name stays as it is")

			var n int
			require.NoError(t, testDB.DbInstance.Get(&n, `SELECT count(*) FROM base.notification WHERE tenant = $1
				AND notification->>'type' = $2 AND (notification->'meteringPoints')::jsonb ? $3`, tenant, string(tt.code), withdrawn))
			assert.Equal(t, 1, n)
			assert.Equal(t, 1, historyRows(t, tenant, msg.Payload.ConversationId))
		})
	}
}

// Pins today's behaviour for an abort of a metering point that is already ACTIVE, as for an ordinary rejection with a
// code that is not a keep-active code: the process state becomes REJECTED, the status stays ACTIVE, the code is stored.
func TestRegistrationAbort_ofAnActiveMeteringPointAsARejection(t *testing.T) {
	const tenant = "TE000263"
	const ecId = "AT00300000000TC000263000000000001"
	const active = "AT0030000000000000000000000263001"
	insertCommunity(t, tenant, ecId, meteringPointRow{active, "ACTIVE", "ACTIVE"})

	handleEcReqOnl(t, tenant, ecId, model.EBMS_ONLINE_REG_ABORT, model.EC_REQ_ONL, active+":203")

	got := meteringPointOf(t, tenant, active)
	assert.Equal(t, string(model.REJECTED), got.State)
	assert.Equal(t, string(model.S_ACTIVE), got.Status)
	require.NotNil(t, got.Code)
	assert.Equal(t, int16(203), *got.Code)
}

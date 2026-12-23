package eda

import (
	"context"
	"fmt"
	"testing"

	"at.ourproject/vfeeg-backend/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// platform#310: EDA rejection code 156 reactivates an ended metering point with today as a fallback date; that date is
// no real restart date, so no supply gap is recorded.
func TestRejectionCode156_noSupplyGap(t *testing.T) {
	const (
		tenant      = "TE000002"
		ecId        = "AT00300000000TC000002000000000001"
		participant = "c3100000-0000-4000-8000-0000000e0310"
		meter       = "AT0030000000000000000000000310601"
	)
	exec := func(q string, args ...interface{}) {
		t.Helper()
		_, err := testDB.DbInstance.Exec(q, args...)
		require.NoError(t, err)
	}
	cleanup := func() {
		exec(`DELETE FROM base.notification WHERE tenant = $1 AND notification::text LIKE '%' || $2 || '%'`, tenant, "310601")
		exec(`DELETE FROM base.processhistory WHERE tenant = $1 AND "conversationId" LIKE '%310601'`, tenant)
		exec(`DELETE FROM base.participant WHERE id = $1`, participant) // cascades to the meter and its gaps
	}
	cleanup()
	t.Cleanup(cleanup)
	exec(`INSERT INTO base.participant (id, tenant, firstname, lastname, status, "createdBy", "lastModifiedBy")
		VALUES ($1, $2, 'Gap', 'Fallback', 'ACTIVE', 'test', 'test')`, participant, tenant)
	exec(`INSERT INTO base.meteringpoint (metering_point_id, participant_id, tenant, direction, status, process_state,
		"modifiedAt", "modifiedBy", "registeredSince", activesince, inactivesince, grid_operator_id)
		VALUES ($1, $2, $3, 'CONSUMPTION', 'INACTIVE', 'INACTIVE', now(), 'test', '2020-01-01', '2020-01-01', '2020-01-10', 'AT003000')`,
		meter, participant, tenant)
	exec(`INSERT INTO base.metering_partition_factor (metering_point_id, participant_id, tenant, "partFact", "createdBy")
		VALUES ($1, $2, $3, 100, 'test')`, meter, participant, tenant)

	msg, err := prepareNotificationMessage(fmt.Sprintf(`{"conversationId":"TE000002202612150000000000000310601",
		"messageId":"AT003000202612150000000000000310601","sender":"AT003000","receiver":"TE000002",
		"messageCode":"ABLEHNUNG_ECON","messageCodeVersion":"01.11","ecId":%q,
		"responseData":[{"meteringPoint":%q,"responseCode":[156]}]}`, ecId, meter),
		model.EBMS_ONLINE_REG_REJECTION, model.EC_REQ_ONL, tenant, ecId, nil, nil, nil)
	require.NoError(t, err)

	protocolEcReqOnlHandler(context.Background(), msg)

	var status string
	var gaps int
	require.NoError(t, testDB.DbInstance.Get(&status, `SELECT status FROM base.meteringpoint WHERE metering_point_id = $1`, meter))
	require.NoError(t, testDB.DbInstance.Get(&gaps, `SELECT count(*) FROM base.meteringpoint_gap WHERE metering_point_id = $1`, meter))
	assert.Equal(t, "ACTIVE", status, "reactivated as before")
	assert.Zero(t, gaps, "the date of code 156 is only a fallback")
}

func TestRejectionOutcome_onlyCode156HasNoGap(t *testing.T) {
	assert.True(t, rejectionOutcome([]int16{ZP_ALREADY_ASSIGNED}).noGap)
	assert.False(t, rejectionOutcome([]int16{99}).noGap)
}

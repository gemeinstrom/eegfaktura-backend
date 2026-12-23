package mqttclient

import (
	"encoding/json"
	"testing"
	"time"

	"at.ourproject/vfeeg-backend/model"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"github.com/jjeffery/civil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/guregu/null.v4"
)

// newTestBroker gives the test a broker of its own (mock client) instead of the shared one, which the code under
// test reaches through Broker(); Broker() is called first so that its once.Do cannot replace this instance later.
func newTestBroker(t *testing.T) *MessageBroker {
	shared := Broker()
	b, err := NewMessageBroker()
	require.NoError(t, err)
	_, err = b.Init(newMockClient)
	require.NoError(t, err)
	instance = b
	t.Cleanup(func() { instance = shared })
	return b
}

// ownBroker returns the payloads published on eda/request of a broker of its own (newTestBroker).
func ownBroker(t *testing.T) chan []byte {
	b := newTestBroker(t)
	payloads := make(chan []byte, 10)
	b.cl.Subscribe("eda/request", 1, func(c mqtt.Client, m mqtt.Message) { payloads <- m.Payload() })
	return payloads
}

func cpfMeter(id, grid string, factor int) *model.ChangePartitionFactorRequest {
	return &model.ChangePartitionFactorRequest{MeteringPoint: id, Direction: "CONSUMPTION",
		GridOperatorId: null.StringFrom(grid), Activation: civil.Today(), PartFact: factor}
}

// platform#297: grid operators reject an ANFORDERUNG_CPF with several metering points, so every metering point gets
// its own request, also when several share a grid operator.
func TestChangePartitionFactorSendsOneRequestPerMeteringPoint(t *testing.T) {
	payloads := ownBroker(t)
	eeg := &model.Eeg{Id: "TE000001", Area: "BEG", CommunityId: "TE00000001212000012121", GridOperator: "TT009999",
		RcNumber: "RC100130", AllocationMode: "DYNAMIC"}

	require.NoError(t, ChangePartitionFactor(eeg, []*model.ChangePartitionFactorRequest{
		cpfMeter("AT0000000000000000000000000000001", "TT009999", 10),
		cpfMeter("AT0000000000000000000000000000002", "TT009999", 20),
		cpfMeter("AT0000000000000000000000000000003", "TT008888", 30),
	}))

	got := map[string]model.EbmsMessage{}
	for i := 0; i < 3; i++ {
		select {
		case p := <-payloads:
			var msg model.EbmsMessage
			require.NoError(t, json.Unmarshal(p, &msg))
			assert.Equal(t, model.EBMS_REQ_CHANGE_PARTFACT, msg.MessageCode)
			require.Len(t, msg.MeterList, 1)
			got[msg.MeterList[0].MeteringPoint] = msg
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of 3 requests sent", i)
		}
	}
	require.Len(t, got, 3)
	for id, want := range map[string]struct {
		receiver string
		factor   int
	}{
		"AT0000000000000000000000000000001": {"TT009999", 10},
		"AT0000000000000000000000000000002": {"TT009999", 20},
		"AT0000000000000000000000000000003": {"TT008888", 30},
	} {
		assert.Equal(t, want.receiver, got[id].Receiver, id)
		assert.Equal(t, want.factor, got[id].MeterList[0].PartFact, id)
	}
}

// All metering points are checked before anything is sent: a later one without grid operator sends none.
func TestChangePartitionFactorSendsNothingWhenAMeteringPointHasNoGridOperator(t *testing.T) {
	payloads := ownBroker(t)
	eeg := &model.Eeg{Id: "TE000001", Area: "BEG", CommunityId: "TE00000001212000012121", RcNumber: "RC100130"}

	require.Error(t, ChangePartitionFactor(eeg, []*model.ChangePartitionFactorRequest{
		cpfMeter("AT0000000000000000000000000000001", "TT009999", 10),
		cpfMeter("AT0000000000000000000000000000002", "", 20),
	}))

	select {
	case <-payloads:
		t.Fatal("a request was sent")
	case <-time.After(200 * time.Millisecond):
	}
}

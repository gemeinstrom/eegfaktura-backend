package api

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"at.ourproject/vfeeg-backend/services"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A test mail without a known result (mail server answered 202 "unconfirmed", or no answer in time) is
// answered 504 with the matching notice instead of "could not be sent"; a real failure keeps its 502 and text.
func TestMailTemplates_TestMailUnconfirmed(t *testing.T) {
	c := newMailTemplateClient(t)
	send := func(code int) map[string]string {
		w := c.json("admin", mtTenant, "POST", "/eeg/mailtemplates/consent-request/test", map[string]interface{}{
			"recipient": "me", "subject": "Test", "bodyHtml": "<p>Hallo</p>"})
		require.Equal(t, code, w.Code, w.Body.String())
		return decode[map[string]string](t, w)
	}

	c.sendErr = fmt.Errorf("%w (SMTP unconfirmed)", services.ErrMailUnconfirmed)
	assert.Equal(t, "Der Mailserver hat den Versand nicht rechtzeitig bestätigt. Die Mail ist sehr wahrscheinlich angekommen – es ist nichts zu tun. Nur wenn der Empfänger sie nicht erhalten hat: erneut senden.", send(http.StatusGatewayTimeout)["message"])

	timeout := status.Error(codes.DeadlineExceeded, "context deadline exceeded")
	c.sendErr = fmt.Errorf("%w (%w)", services.ErrMailUnknown, timeout)
	assert.Equal(t, "Der Mailserver hat nicht rechtzeitig geantwortet. Ob die Mail verschickt wurde, ist unklar – bitte beim Empfänger nachfragen und sie nur erneut senden, wenn sie nicht angekommen ist.", send(http.StatusGatewayTimeout)["message"])

	c.sendErr = errors.New("mailbox unavailable")
	assert.Equal(t, "Die Testmail konnte nicht verschickt werden.", send(http.StatusBadGateway)["message"])
}

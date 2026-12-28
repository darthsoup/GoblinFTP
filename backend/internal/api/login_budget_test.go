package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/darthsoup/goblinftp/internal/api"
	"github.com/darthsoup/goblinftp/internal/sso"
	"github.com/darthsoup/goblinftp/internal/transfer"
)

func TestSuccessfulLoginsNeverThrottle(t *testing.T) {
	cfg := defaultTestConfig() // LoginMaxAttempts: 5, so the per-IP budget is 20
	cfg.MaxSessionsPerIP = 100
	app, _, _ := newTestApp(t, cfg, staticDialOption())
	for i := range 25 {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, newConnectRequest(t, validPayload()))
		require.Equal(t, http.StatusOK, rec.Code, "login %d: %s", i+1, rec.Body.String())
	}
}

func TestSuccessfulSSOLoginsNeverThrottle(t *testing.T) {
	cfg := ssoEnabledConfig()
	cfg.MaxSessionsPerIP = 100
	app, _, _ := newTestApp(t, cfg, staticDialOption())
	for i := range 25 {
		token, err := sso.Encrypt(&sso.Payload{
			Type: "ftp", Host: "h", Port: 21, Username: fmt.Sprintf("u%d", i), Password: "p",
			Exp: time.Now().Add(time.Minute).Unix(),
		}, cfg.SSOSecret)
		require.NoError(t, err)
		pending, csrf := establishSSO(t, app, token)
		rec := doSSOConnect(app, pending, csrf, "")
		require.Equal(t, http.StatusOK, rec.Code, "login %d: %s", i+1, rec.Body.String())
	}
}

func TestSuccessfulLoginClearsTheAccountFailures(t *testing.T) {
	cfg := defaultTestConfig() // LoginMaxAttempts: 5
	var dialErr error
	app, _, _ := newTestApp(t, cfg, api.WithDial(func(api.DialRequest) (transfer.Client, *api.HostKeyPrompt, error) {
		if dialErr != nil {
			return nil, nil, dialErr
		}
		return workingMock(), nil, nil
	}))
	connect := func() int {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, newConnectRequest(t, validPayload()))
		return rec.Code
	}
	for range 2 {
		dialErr = transfer.ErrAuthFailed
		for range 4 {
			require.Equal(t, http.StatusUnauthorized, connect())
		}
		dialErr = nil
		require.Equal(t, http.StatusOK, connect())
	}
}

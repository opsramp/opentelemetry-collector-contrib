package opsrampotlpexporter

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.uber.org/zap"
)

// testSecuritySettings points at a local token server, so tests need neither
// real credentials nor network access.
func testSecuritySettings(t *testing.T) SecuritySettings {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"test-token"}`))
	}))
	t.Cleanup(server.Close)
	return SecuritySettings{
		OAuthServiceURL: server.URL,
		ClientID:        "test-client-id",
		ClientSecret:    "test-client-secret",
		OtelExporterSetting: CustomtOtelSetting{
			GrpcMaxSendSize: 1 << 20,
			GrpcMaxRecvSize: 1 << 20,
		},
	}
}

func sendTestLog(t *testing.T, endpoint string, skipVerify bool) error {
	t.Helper()
	cfg := createDefaultConfig().(*Config)
	cfg.ClientConfig.Endpoint = endpoint
	cfg.ClientConfig.TLS.InsecureSkipVerify = skipVerify
	cfg.Security = testSecuritySettings(t)
	exp := &opsrampOTLPExporter{
		config:      cfg,
		settings:    componenttest.NewNopTelemetrySettings(),
		accessToken: "secret-token",
		logger:      zap.NewNop(),
	}
	require.NoError(t, exp.start(context.Background(), componenttest.NewNopHost()))
	t.Cleanup(func() { _ = exp.shutdown(context.Background()) })

	logs := plog.NewLogs()
	record := logs.ResourceLogs().AppendEmpty().ScopeLogs().AppendEmpty().LogRecords().AppendEmpty()
	record.Body().SetStr("customer log")
	record.SetTimestamp(1)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return exp.pushLogs(ctx, logs)
}

func TestGetAuthToken_UntrustedCertificateIsRejected(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"access_token":"attacker-token"}`))
	}))
	t.Cleanup(server.Close)

	token, err := getAuthToken(SecuritySettings{OAuthServiceURL: server.URL, ClientID: "id", ClientSecret: "secret"}, TLSOptions{})

	require.ErrorContains(t, err, "certificate")
	require.Empty(t, token)
	require.Zero(t, requests.Load(), "credentials were sent to an untrusted server")
}

func TestPushLogs_UntrustedCertificateIsRejected(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)

	require.Error(t, sendTestLog(t, server.Listener.Addr().String(), false))
	require.Zero(t, requests.Load(), "logs were sent to an untrusted server")
}

func TestPushLogs_NeverFallsBackToPlaintext(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	const tlsHandshakeRecord = 0x16
	var tlsAttempts, plaintext atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			first := make([]byte, 1)
			if _, err := conn.Read(first); err == nil {
				if first[0] == tlsHandshakeRecord {
					tlsAttempts.Add(1)
				} else {
					plaintext.Add(1)
				}
			}
			_ = conn.Close() // break the handshake, as an attacker would
		}
	}()

	require.Error(t, sendTestLog(t, listener.Addr().String(), true))
	require.NotZero(t, tlsAttempts.Load())
	require.Zero(t, plaintext.Load(), "exporter fell back to an unencrypted connection")
}

func TestTLSServerName(t *testing.T) {
	require.Equal(t, "logs.example.com", tlsServerName("logs.example.com", "10.0.0.1:443"))
	require.Equal(t, "10.0.0.1", tlsServerName("", "10.0.0.1:443"))
	require.Equal(t, "::1", tlsServerName("", "[::1]:443"))
}

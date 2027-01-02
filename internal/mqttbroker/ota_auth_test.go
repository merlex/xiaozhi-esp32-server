package mqttbroker

import (
	"errors"
	"strings"
	"testing"

	"github.com/merlex/xiaozhi-esp32-server/internal/mqttclient"
)

func TestBrokerConnackCodes(t *testing.T) {
	srv, err := Listen("127.0.0.1:0", "device-server", Hooks{
		Authenticate: func(clientID, username, password, remoteAddr string) (AuthInfo, error) {
			if password == "unactivated" {
				return AuthInfo{}, ErrNotAuthorized
			}
			return AuthInfo{}, errors.New("generic failure")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve() }()
	t.Cleanup(func() { _ = srv.Close() })

	if _, err := mqttclient.Dial(srv.Addr(), mqttclient.Options{
		ClientID: "GID_d@@@aa_bb@@@aa_bb",
		Username: "u",
		Password: "unactivated",
	}); err == nil || !strings.Contains(err.Error(), "code 5") {
		t.Fatalf("expected CONNACK 5 for ErrNotAuthorized, got %v", err)
	}

	if _, err := mqttclient.Dial(srv.Addr(), mqttclient.Options{
		ClientID: "GID_d@@@aa_bb@@@aa_bb",
		Username: "u",
		Password: "bad",
	}); err == nil || !strings.Contains(err.Error(), "code 4") {
		t.Fatalf("expected CONNACK 4 for generic error, got %v", err)
	}
}

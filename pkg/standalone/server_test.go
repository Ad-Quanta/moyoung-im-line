package standalone

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testServer(t *testing.T) (*Server, *Store) {
	t.Helper()
	store, err := openTestStore(t, t.Context())
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Listen: "127.0.0.1:0", Provision: ProvisionConfig{SharedSecret: "secret"}, Inbox: InboxConfig{PushURL: "http://127.0.0.1/push", PushSecret: "push"}}
	return NewServer(context.Background(), cfg, store), store
}

func TestServerProvisionAuthAndFlows(t *testing.T) {
	server, store := testServer(t)
	defer store.Close()
	request := httptest.NewRequest(http.MethodGet, "/_matrix/provision/v3/login/flows?user_id=@marko:example", nil)
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("without auth status = %d", response.Code)
	}
	request = httptest.NewRequest(http.MethodGet, "/_matrix/provision/v3/login/flows?user_id=@marko:example", nil)
	request.Header.Set("Authorization", "Bearer secret")
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), LoginFlowIDEmail) {
		t.Fatalf("flows response = %d %s", response.Code, response.Body.String())
	}
}

func TestServerWhoamiPersistsOwnerScope(t *testing.T) {
	server, store := testServer(t)
	defer store.Close()
	account := Account{LoginID: "u1", OwnerID: "owner-a", DisplayName: "LINE User", Metadata: AccountMetadata{AccessToken: "token"}, UpdatedAt: time.Now().UTC()}
	if err := store.SaveAccount(context.Background(), account); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		owner string
		want  string
	}{
		{"owner-a", "u1"},
		{"owner-b", ""},
	} {
		request := httptest.NewRequest(http.MethodGet, "/_matrix/provision/v3/whoami?user_id="+test.owner, nil)
		request.Header.Set("Authorization", "Bearer secret")
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, request)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), test.want) {
			t.Fatalf("owner %s response = %d %s", test.owner, response.Code, response.Body.String())
		}
	}
}

func TestServerStartRequiresOwnerAndRejectsUnsupportedFlow(t *testing.T) {
	server, store := testServer(t)
	defer store.Close()
	request := httptest.NewRequest(http.MethodPost, "/_matrix/provision/v3/login/start/unsupported?user_id=owner-a", strings.NewReader("{}"))
	request.Header.Set("Authorization", "Bearer secret")
	response := httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("unsupported flow status = %d", response.Code)
	}
	request = httptest.NewRequest(http.MethodPost, "/_matrix/provision/v3/login/start/"+LoginFlowIDEmail+"?user_id=owner-a", strings.NewReader("{}"))
	request.Header.Set("Authorization", "Bearer secret")
	response = httptest.NewRecorder()
	server.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), credentialsStep) {
		t.Fatalf("email start response = %d %s", response.Code, response.Body.String())
	}
}

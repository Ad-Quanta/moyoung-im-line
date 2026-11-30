package standalone

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNormalizeInboxPushBaseURL(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "raw base", in: "http://im-router/internal/line", want: "http://im-router/internal/line"},
		{name: "events suffix", in: "http://im-router/internal/line/events", want: "http://im-router/internal/line"},
		{name: "chats suffix", in: "http://im-router/internal/line/chats", want: "http://im-router/internal/line"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizeInboxPushBaseURL(tc.in)
			if err != nil {
				t.Fatalf("normalizeInboxPushBaseURL returned error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("normalizeInboxPushBaseURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestPushContactName(t *testing.T) {
	var got map[string]string
	router := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/internal/line/contacts" || req.Header.Get("Authorization") != "Bearer secret" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := json.NewDecoder(req.Body).Decode(&got); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer router.Close()
	client, err := NewInboxPushClient(router.URL+"/internal/line/contacts", "secret")
	if err != nil {
		t.Fatal(err)
	}
	if err := client.pushContactName(t.Context(), "u-self", "u-peer", "新备注"); err != nil {
		t.Fatal(err)
	}
	if got["login_id"] != "u-self" || got["contact_id"] != "u-peer" || got["display_name"] != "新备注" {
		t.Fatalf("pushed contact = %+v", got)
	}
}

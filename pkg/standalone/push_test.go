package standalone

import "testing"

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

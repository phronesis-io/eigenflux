package cmd

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRecentFriendsCLI(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"default", nil, "5"},
		{"custom", []string{"--limit", "50"}, "50"},
		{"zero", []string{"--limit", "0"}, ""},
		{"too large", []string{"--limit", "51"}, ""},
		{"no target argument", []string{"other"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != http.MethodGet || r.URL.Path != "/api/v2/relations/recent-friends" || r.URL.RawQuery != "limit="+tc.want || r.Header.Get("Authorization") == "" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"code":0,"data":{"friends":[]}}`))
			}))
			defer server.Close()
			runtimeTestConfig(t, server.URL, true)
			cmd := newRecentFriendsCmd()
			cmd.SetArgs(append([]string{}, tc.args...))
			err := cmd.Execute()
			if tc.want == "" {
				if err == nil || calls != 0 {
					t.Fatalf("err=%v calls=%d", err, calls)
				}
			} else if err != nil || calls != 1 {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
		})
	}
}

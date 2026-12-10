package announcements

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"vsc-node/modules/common"

	"github.com/vsc-eco/hivego"
)

// accountsServer answers every call with one get_accounts result whose
// `created` field is the raw JSON value given.
func accountsServer(t *testing.T, created string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":0,"result":[{"name":"magi.test","memo_key":"STM1","created":%s}]}`, created)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newAnnounceManager(t *testing.T, url string) *AnnouncementsManager {
	t.Helper()
	return &AnnouncementsManager{
		conf:   common.NewIdentityConfig(t.TempDir()),
		client: hivego.NewHiveRpc([]string{url}),
	}
}

// A malformed get_accounts reply is an error from announce, not a node crash.
// announce runs the way Start runs it: in a bare goroutine, no recover, so a
// panic inside hivego fails the whole test binary.
func TestAnnounceMalformedAccountReplyIsAnError(t *testing.T) {
	for _, created := range []string{
		`0`,   // 1 byte: hivego CustomTime slices [1:0] and panicked
		`"x"`, // a string that is not a time: hivego returns a parse error
	} {
		t.Run(created, func(t *testing.T) {
			a := newAnnounceManager(t, accountsServer(t, created).URL)
			done := make(chan error, 1)
			go func() { done <- a.announce(context.Background()) }()
			select {
			case err := <-done:
				if err == nil || !strings.Contains(err.Error(), "failed to get account") {
					t.Fatalf("announce: want a get-account error, got %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("announce did not return")
			}
		})
	}
}

// A well-formed reply passes through unchanged.
func TestSafeGetAccountWellFormedReply(t *testing.T) {
	a := newAnnounceManager(t, accountsServer(t, `"2026-12-10T00:00:00"`).URL)
	accounts, err := a.safeGetAccount([]string{"magi.test"})
	if err != nil {
		t.Fatalf("safeGetAccount: %v", err)
	}
	if len(accounts) != 1 || accounts[0].Name != "magi.test" || accounts[0].MemoKey != "STM1" {
		t.Fatalf("safeGetAccount: got %+v", accounts)
	}
}

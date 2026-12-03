package hive_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"vsc-node/lib/hive"

	"github.com/vsc-eco/hivego"
)

// HIVE-API-MALFORMED-REPLY-CRASH-1: one bad or lagging Hive API must yield an
// error the caller retries or reports, never a panic in a goroutine.

func replyServer(t *testing.T, body string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRefBlockPrefix(t *testing.T) {
	got, err := hive.RefBlockPrefix("0000007bdeadbeefdeadbeefdeadbeefdeadbeef")
	if err != nil || got != 0xefbeadde {
		t.Fatalf("a 20-byte block id: got %#x, %v; want 0xefbeadde", got, err)
	}
	for _, id := range []string{"", "00000001", "0000007bdeadbeef", "zz", "0000007bdeadbeefdeadbeefdeadbeefdeadbeef00"} {
		if _, err := hive.RefBlockPrefix(id); err == nil {
			t.Errorf("block id %q accepted, want an error", id)
		}
	}
}

// A real API answers get_block for a block it does not have yet with an empty
// result (api.hive.blog, 12-03); hivego then panics slicing the empty block id.
func TestPopulateSigningProps_MissingBlockIsAnError(t *testing.T) {
	srv := replyServer(t, `[{"jsonrpc":"2.0","result":{},"id":0}]`)
	b := hive.TransactionBroadcaster{Client: hivego.NewHiveRpc([]string{srv.URL})}
	tx := hivego.HiveTransaction{}
	if err := b.PopulateSigningProps(&tx, []int{5}); err == nil {
		t.Fatalf("signing props from a block the API does not have: no error (tx %+v)", tx)
	}
}

func TestPopulateSigningProps_ShortHeadBlockIdIsAnError(t *testing.T) {
	srv := replyServer(t, `{"jsonrpc":"2.0","id":1,"result":{"head_block_number":123,"head_block_id":"00000001","time":"2026-10-02T00:00:00"}}`)
	b := hive.TransactionBroadcaster{Client: hivego.NewHiveRpc([]string{srv.URL})}
	tx := hivego.HiveTransaction{}
	if err := b.PopulateSigningProps(&tx, nil); err == nil {
		t.Fatalf("signing props from a 4-byte head_block_id: no error (tx %+v)", tx)
	}
}

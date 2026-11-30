package gateway

import (
	"bytes"
	"log"
	"net/http"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestPairRateLimitRejectsBeforeStore(t *testing.T) {
	oldMax, oldWin := pairRateLimitMax, pairRateLimitWindow
	pairRateLimitMax = 2
	pairRateLimitWindow = time.Minute
	defer func() {
		pairRateLimitMax = oldMax
		pairRateLimitWindow = oldWin
	}()

	logged := make(chan string, 2)
	original := log.Writer()
	log.SetOutput(testLogSink(func(p []byte) {
		if bytes.Contains(p, []byte("pairing_rate_limited")) {
			logged <- string(p)
		}
	}))
	t.Cleanup(func() { log.SetOutput(original) })
	h := startGatewayClock(t, newStepClock())
	body := map[string]string{"pairing_id": "p_missing", "secret": "s", "session_key": "k"}
	for _, path := range []string{"/v1/pair/redeem", "/v1/pair/collect"} {
		raw := pairPOSTStatus(t, h, path, body, http.StatusBadRequest)
		if got := errCode(t, raw); got != proto.PAIRING_REJECTED {
			t.Fatalf("%s under quota: %s", path, raw)
		}
	}
	for _, path := range []string{"/v1/pair/redeem", "/v1/pair/collect"} {
		raw := pairPOSTStatus(t, h, path, body, http.StatusTooManyRequests)
		if got := errCode(t, raw); got != "PAIRING_RATE_LIMITED" {
			t.Fatalf("%s over quota: %s", path, raw)
		}
		select {
		case line := <-logged:
			if !bytes.Contains([]byte(line), []byte("pairing_rate_limited path="+path)) {
				t.Fatalf("unexpected limit log: %s", line)
			}
		default:
			t.Fatalf("no rate limit log for %s", path)
		}
	}
	var n int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM pairings`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("rate limit must not write pairings, got %d", n)
	}
}

func ioReadAll(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	buf := bytes.NewBuffer(nil)
	_, err := buf.ReadFrom(resp.Body)
	return buf.Bytes(), err
}

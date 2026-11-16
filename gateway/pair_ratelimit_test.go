package gateway

import (
	"bytes"
	"encoding/json"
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

	clock := newStepClock()
	h := startGatewayClock(t, clock)
	body, _ := json.Marshal(map[string]any{
		"pairing_id": "p_missing", "secret": "s", "session_key": "k",
		"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
	})
	var bodies [][]byte
	for i := 0; i < 3; i++ {
		req, err := http.NewRequest("POST", h.url+"/v1/pair/redeem", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := ioReadAll(resp)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
		}
		bodies = append(bodies, raw)
	}
	if !bytes.Equal(bodies[0], bodies[1]) || !bytes.Equal(bodies[1], bodies[2]) {
		t.Fatalf("rate-limit body must match pairing rejected: %s / %s / %s", bodies[0], bodies[1], bodies[2])
	}
	if !bytes.Contains(bodies[2], []byte(proto.PAIRING_REJECTED)) {
		t.Fatalf("body=%s", bodies[2])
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

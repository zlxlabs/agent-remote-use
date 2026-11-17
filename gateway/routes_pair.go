package gateway

import (
	"net/http"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// kindPairPublic 让 mount 走 authenticate 时跳过 Bearer（routes.go 不在本卡范围，
// 不能给未认证路径单独挂 mux）。
const kindPairPublic = "pair-public"

var pairPublic = []string{kindPairPublic}

func init() { registerRoutes(pairRoutes()...) }

func pairRoutes() []route {
	return []route{
		{method: "POST", path: "/v1/admin/pairings", kinds: adminOnly, fn: handlePairingCreate},
		{method: "GET", path: "/v1/admin/pairings", kinds: adminOnly, fn: handlePairingList},
		{method: "POST", path: "/v1/admin/pairings/approve", kinds: adminOnly, fn: handlePairingApprove},
		{method: "POST", path: "/v1/admin/pairings/reject", kinds: adminOnly, fn: handlePairingReject},
		{method: "POST", path: "/v1/pair/redeem", kinds: pairPublic, fn: handlePairRedeem},
		{method: "POST", path: "/v1/pair/collect", kinds: pairPublic, fn: handlePairCollect},
	}
}

func handlePairingCreate(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		GrantTokenID  string `json:"grant_token_id"`
		TTLSeconds    int    `json:"ttl_seconds"`
		ReplaceDevice string `json:"replace_device"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.GrantTokenID == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "grant_token_id required"))
		return
	}
	id, secret, expiresAt, err := g.createPairingWithReplace(req.GrantTokenID, req.TTLSeconds, req.ReplaceDevice)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pairing_id": id,
		"secret":     secret,
		"expires_at": expiresAt,
	})
}

func handlePairingList(g *Gateway, _ *identity, w http.ResponseWriter, _ *http.Request) {
	list, err := g.listPairings()
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pairings": list})
}

func handlePairingApprove(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		PairingID string   `json:"pairing_id"`
		Resources []string `json:"resources"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	device, replaced, diff, err := g.approvePairingDetailed(req.PairingID, req.Resources)
	if err != nil {
		writeErr(w, err)
		return
	}
	out := map[string]any{"state": pairingApproved, "device": device}
	if replaced {
		out["replace"] = true
		out["grant_diff"] = diff
	}
	writeJSON(w, http.StatusOK, out)
}

func handlePairingReject(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		PairingID string `json:"pairing_id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := g.rejectPairing(req.PairingID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": pairingRejected})
}

func handlePairRedeem(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	if !g.pairRateAllow(r) {
		writeErr(w, pairingRejectedErr)
		return
	}
	var req struct {
		PairingID        string   `json:"pairing_id"`
		Secret           string   `json:"secret"`
		SessionKey       string   `json:"session_key"`
		DeviceName       string   `json:"device_name"`
		Platform         string   `json:"platform"`
		OfferedResources []string `json:"offered_resources"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, pairingRejectedErr)
		return
	}
	if err := g.redeemPairing(req.PairingID, req.Secret, req.SessionKey, req.DeviceName, req.Platform, req.OfferedResources); err != nil {
		if proto.Is(err, proto.PAIRING_REJECTED) {
			writeErr(w, pairingRejectedErr)
			return
		}
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": pairingPending})
}

func handlePairCollect(g *Gateway, _ *identity, w http.ResponseWriter, r *http.Request) {
	if !g.pairRateAllow(r) {
		writeErr(w, pairingRejectedErr)
		return
	}
	var req struct {
		PairingID  string `json:"pairing_id"`
		SessionKey string `json:"session_key"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, pairingRejectedErr)
		return
	}
	state, device, token, oldID, err := g.collectPairing(req.PairingID, req.SessionKey)
	if err != nil {
		if proto.Is(err, proto.PAIRING_REJECTED) {
			writeErr(w, pairingRejectedErr)
			return
		}
		writeErr(w, err)
		return
	}
	if oldID != "" {
		g.nodeTokenRevokedDisconnect(device, oldID)
	}
	out := map[string]any{"state": state}
	if state == pairingApproved {
		out["device"] = device
		out["node_token"] = token
	}
	writeJSON(w, http.StatusOK, out)
}

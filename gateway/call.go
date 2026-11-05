package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type callResponse struct {
	CallID string          `json:"call_id"`
	Status string          `json:"status"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func callFingerprint(leaseID, resource, tool string, params []byte) string {
	h := sha256.New()
	for _, field := range [][]byte{[]byte(leaseID), []byte(resource), []byte(tool), params} {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(field)))
		_, _ = h.Write(length[:])
		_, _ = h.Write(field)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (g *Gateway) dispatchCall(ctx context.Context, id *identity, callID, leaseID, resource, tool string, params json.RawMessage) (*callResponse, error) {
	if params == nil {
		params = json.RawMessage("null")
	}
	if err := g.checkFileRefs(id, resource, tool, params); err != nil {
		return nil, err
	}
	fingerprint := callFingerprint(leaseID, resource, tool, params)

	g.mu.Lock()
	existing, err := g.getCall(id.tokenID, callID)
	if err != nil {
		g.mu.Unlock()
		return nil, err
	}
	if existing != nil {
		g.mu.Unlock()
		if existing.ParamsHash != fingerprint {
			return nil, proto.NewError(proto.CALL_ID_CONFLICT, "same call_id with different request")
		}
		resp, err := g.callRowResponse(existing)
		if err != nil {
			return nil, err
		}
		return resp, nil
	}

	l, err := g.getLease(leaseID)
	if err != nil {
		g.mu.Unlock()
		return nil, err
	}
	if l.HolderTokenID != id.tokenID {
		g.mu.Unlock()
		return nil, proto.NewError(proto.UNAUTHORIZED, "lease not held by this token")
	}
	if l.ReleasedAt != nil {
		g.mu.Unlock()
		return nil, proto.NewError(proto.LEASE_EXPIRED, "lease released")
	}
	if l.Resource != resource {
		g.mu.Unlock()
		return nil, proto.NewError(proto.BAD_REQUEST, "resource does not match lease")
	}

	row := callRow{
		TokenID:    id.tokenID,
		CallID:     callID,
		ParamsHash: fingerprint,
		LeaseID:    leaseID,
		Device:     l.Device,
		Resource:   resource,
		Tool:       tool,
		Params:     string(params),
		Status:     proto.CallRunning,
	}
	if err := g.insertCall(row); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	sess := g.conns[l.Device]
	g.mu.Unlock()

	proto.Log(callID, leaseID, l.Device, "call accepted")
	if sess == nil {
		_ = g.updateCall(id.tokenID, callID, proto.CallFailed, "", proto.DEVICE_UNAVAILABLE)
		return nil, proto.NewError(proto.DEVICE_UNAVAILABLE, "node not connected")
	}

	dispatchID, err := proto.NewID("d_")
	if err != nil {
		return nil, err
	}
	msg := proto.WSMessage{
		Type:       "call",
		CallID:     callID,
		DispatchID: dispatchID,
		LeaseID:    leaseID,
		Device:     l.Device,
		Resource:   resource,
		Tool:       tool,
		Params:     params,
	}
	ch := sess.watch(dispatchID)
	if err := sess.write(msg); err != nil {
		sess.unwatch(dispatchID)
		_ = g.updateCall(id.tokenID, callID, proto.CallUnknown, "", proto.CallUnknown)
		return &callResponse{CallID: callID, Status: proto.CallUnknown, Error: proto.CallUnknown}, nil
	}
	select {
	case result := <-ch:
		status := result.Status
		if status == "" {
			status = proto.CallSucceeded
		}
		errText := result.Error
		var resultBytes string
		if len(result.Result) > 0 {
			resultBytes = string(result.Result)
		}
		if err := g.updateCall(id.tokenID, callID, status, resultBytes, errText); err != nil {
			return nil, err
		}
		expanded, err := g.expandResultFile(result.Result)
		if err != nil {
			return nil, err
		}
		return &callResponse{CallID: callID, Status: status, Result: expanded, Error: errText}, nil
	case <-ctx.Done():
		sess.unwatch(dispatchID)
		_ = g.updateCall(id.tokenID, callID, proto.CallUnknown, "", proto.CallUnknown)
		return &callResponse{CallID: callID, Status: proto.CallUnknown, Error: proto.CallUnknown}, nil
	}
}

func (g *Gateway) callRowResponse(c *callRow) (*callResponse, error) {
	resp := &callResponse{CallID: c.CallID, Status: c.Status}
	if c.Result.Valid {
		expanded, err := g.expandResultFile(json.RawMessage(c.Result.String))
		if err != nil {
			return nil, err
		}
		resp.Result = expanded
	}
	if c.Err.Valid {
		resp.Error = c.Err.String
	}
	return resp, nil
}

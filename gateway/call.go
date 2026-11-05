package gateway

import (
	"context"
	"encoding/json"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type callResponse struct {
	CallID string          `json:"call_id"`
	Status string          `json:"status"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func (g *Gateway) dispatchCall(ctx context.Context, id *identity, callID, leaseID, resource, tool string, params json.RawMessage) (*callResponse, error) {
	if params == nil {
		params = json.RawMessage("null")
	}
	ph := hashBytes(params)

	g.mu.Lock()
	existing, err := g.getCall(id.tokenID, callID)
	if err != nil {
		g.mu.Unlock()
		return nil, err
	}
	if existing != nil {
		g.mu.Unlock()
		if existing.ParamsHash != ph {
			return nil, proto.NewError(proto.CALL_ID_CONFLICT, "same call_id with different params")
		}
		return callRowResponse(existing), nil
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
		ParamsHash: ph,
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
		return &callResponse{CallID: callID, Status: status, Result: result.Result, Error: errText}, nil
	case <-ctx.Done():
		sess.unwatch(dispatchID)
		_ = g.updateCall(id.tokenID, callID, proto.CallUnknown, "", proto.CallUnknown)
		return &callResponse{CallID: callID, Status: proto.CallUnknown, Error: proto.CallUnknown}, nil
	}
}

func callRowResponse(c *callRow) *callResponse {
	resp := &callResponse{CallID: c.CallID, Status: c.Status}
	if c.Result.Valid {
		resp.Result = json.RawMessage(c.Result.String)
	}
	if c.Err.Valid {
		resp.Error = c.Err.String
	}
	return resp
}

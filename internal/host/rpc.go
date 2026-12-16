package host

import (
	"encoding/json"
	"strconv"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
)

// Inbound is one request or notification from a client, already checked for
// JSON-RPC shape by the server.
type Inbound struct {
	ID      *uint64 // nil for a notification
	Method  string
	Channel string
	Params  json.RawMessage
}

type rpcResult struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      uint64          `json:"id"`
	Result  json.RawMessage `json:"result"`
}

type rpcError struct {
	JSONRPC string                `json:"jsonrpc"`
	ID      uint64                `json:"id"`
	Error   ahptypes.JsonRpcError `json:"error"`
}

type rpcNotification struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic("host: encode: " + err.Error())
	}
	return b
}

func resultMessage(id uint64, result any) []byte {
	return mustJSON(rpcResult{JSONRPC: "2.0", ID: id, Result: mustJSON(result)})
}

func errorMessage(id uint64, code int32, message string, data any) []byte {
	e := ahptypes.JsonRpcError{Code: code, Message: message}
	if data != nil {
		e.Data = mustJSON(data)
	}
	return mustJSON(rpcError{JSONRPC: "2.0", ID: id, Error: e})
}

func notificationMessage(method string, params any) []byte {
	return mustJSON(rpcNotification{JSONRPC: "2.0", Method: method, Params: params})
}

// envelope is ahptypes.ActionEnvelope with the action kept as raw JSON, so a
// rejected action is echoed exactly as the client sent it.
type envelope struct {
	Channel         string                 `json:"channel"`
	Action          json.RawMessage        `json:"action"`
	ServerSeq       int64                  `json:"serverSeq"`
	Origin          *ahptypes.ActionOrigin `json:"origin,omitempty"`
	RejectionReason *string                `json:"rejectionReason,omitempty"`
}

func encodeCursor(offset int) string { return strconv.Itoa(offset) }

func decodeCursor(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

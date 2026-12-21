package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/canvas"
	"github.com/jedwards1230/scrim/internal/canvasdata"
)

// Canvas storage tools (#201): get/set/delete/list a canvas's SHARED data on a
// hub, the machine-API side of the scrim.storage store (#200, internal/
// canvasdata). Hub mode only -- the local daemon has no store.
//
// Only the shared scope is reachable, by construction rather than by a check:
// no tool takes a scope, canvasDataBackend has no scope parameter, and the hub
// backend builds every storage path with the shared scope as a constant and a
// key held to canvasdata's grammar. So no argument an agent can pass -- a
// "viewer" scope, a key like "../viewers", a crafted canvas id -- can address
// the viewer scope (private to a signed-in browser person, and refused to every
// machine credential anyway) or the viewer purge route (DELETE .../data/viewers,
// which the bare admin push token this server may hold IS allowed to call).

// canvasDataBackend is the canvas-storage seam. It is a separate interface from
// backend on purpose: only hubBackend implements it, and newServer registers
// the storage tools only when the backend does, so local mode simply has none.
// Every method addresses the canvas's shared scope.
type canvasDataBackend interface {
	ListData(ctx context.Context, id string) ([]canvasdata.KeyInfo, error)
	// GetData returns the stored value's canonical JSON encoding.
	GetData(ctx context.Context, id, key string) (json.RawMessage, error)
	// SetData stores value, which must be one JSON document; the hub validates
	// it strictly and stores it canonically re-encoded.
	SetData(ctx context.Context, id, key string, value []byte) error
	// DeleteData removes key; deleting a key that isn't stored succeeds.
	DeleteData(ctx context.Context, id, key string) error
}

var _ canvasDataBackend = (*hubBackend)(nil)

// registerDataTools adds the four storage tools to srv. Called only when the
// backend implements canvasDataBackend (hub mode).
func registerDataTools(srv *mcp.Server, s *server) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_canvas_data",
		Description: "List the keys in a canvas's shared stored data (the data its script keeps through scrim.storage with scope \"shared\") with each key's size in bytes. Returns no values. Hub mode only; a viewer's private data is not reachable.",
		Annotations: toolAnnotations("list_canvas_data", "List canvas data", false, true),
	}, s.handleListCanvasData)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_canvas_data",
		Description: "Read one value from a canvas's shared stored data. Returns the value as JSON text, canonically encoded (object keys sorted, no insignificant whitespace), so it may be spelled differently from what was stored. Hub mode only.",
		Annotations: toolAnnotations("get_canvas_data", "Get canvas data", false, true),
	}, s.handleGetCanvasData)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "set_canvas_data",
		Description: "Store one value in a canvas's shared stored data, e.g. to seed a canvas before a person opens it; its script reads it with scrim.storage.get(key, {scope: \"shared\"}). value is JSON TEXT: one strict JSON document up to 64 KiB, so a string must be quoted (\"\\\"hello\\\"\"). Keys are 1-128 characters of A-Z a-z 0-9 . _ : - starting with a letter or digit. The shared scope holds at most 256 keys and 512 KiB. Needs write access to the canvas; last write wins. Hub mode only.",
		Annotations: toolAnnotations("set_canvas_data", "Set canvas data", false, true),
	}, s.handleSetCanvasData)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "delete_canvas_data",
		Description: "Delete one key from a canvas's shared stored data. Succeeds whether or not the key was stored. Needs write access to the canvas. Hub mode only.",
		Annotations: toolAnnotations("delete_canvas_data", "Delete canvas data", true, true),
	}, s.handleDeleteCanvasData)
}

// ── tool: list_canvas_data ──────────────────────────────────────────────────

type listCanvasDataInput struct {
	ID string `json:"id" jsonschema:"canvas id (required)"`
}

type listCanvasDataOutput struct {
	ID   string               `json:"id"`
	Keys []canvasdata.KeyInfo `json:"keys"`
}

func (s *server) handleListCanvasData(ctx context.Context, req *mcp.CallToolRequest, in listCanvasDataInput) (*mcp.CallToolResult, listCanvasDataOutput, error) {
	ctx = s.actorContext(ctx, req)
	if canvas.ValidateID(in.ID) != nil {
		return errorResult(errInvalidCanvasID.Error()), listCanvasDataOutput{}, nil
	}
	keys, err := s.data.ListData(ctx, in.ID)
	if err != nil {
		return dataErrorResult(err), listCanvasDataOutput{}, nil
	}
	if keys == nil {
		keys = []canvasdata.KeyInfo{}
	}
	return textResult(fmt.Sprintf("%d key(s) in the shared data of %s", len(keys), in.ID)),
		listCanvasDataOutput{ID: in.ID, Keys: keys}, nil
}

// ── tool: get_canvas_data ───────────────────────────────────────────────────

type canvasDataKeyInput struct {
	ID  string `json:"id" jsonschema:"canvas id (required)"`
	Key string `json:"key" jsonschema:"key in the canvas's shared data (required)"`
}

type getCanvasDataOutput struct {
	ID  string `json:"id"`
	Key string `json:"key"`
	// Value is the stored value as JSON text, in its canonical encoding.
	Value string `json:"value"`
}

func (s *server) handleGetCanvasData(ctx context.Context, req *mcp.CallToolRequest, in canvasDataKeyInput) (*mcp.CallToolResult, getCanvasDataOutput, error) {
	ctx = s.actorContext(ctx, req)
	if msg := validateDataKey(in.ID, in.Key); msg != "" {
		return errorResult(msg), getCanvasDataOutput{}, nil
	}
	val, err := s.data.GetData(ctx, in.ID, in.Key)
	if err != nil {
		return dataErrorResult(err), getCanvasDataOutput{}, nil
	}
	return textResult(string(val)), getCanvasDataOutput{ID: in.ID, Key: in.Key, Value: string(val)}, nil
}

// ── tool: set_canvas_data ───────────────────────────────────────────────────

type setCanvasDataInput struct {
	ID    string `json:"id" jsonschema:"canvas id (required)"`
	Key   string `json:"key" jsonschema:"key in the canvas's shared data (required)"`
	Value string `json:"value" jsonschema:"the value as JSON text: one JSON document up to 64 KiB, e.g. {\"theme\":\"dark\"}, [1,2], 42, true, or a quoted string \"\\\"hello\\\"\" (required)"`
}

type canvasDataKeyOutput struct {
	ID  string `json:"id"`
	Key string `json:"key"`
}

func (s *server) handleSetCanvasData(ctx context.Context, req *mcp.CallToolRequest, in setCanvasDataInput) (*mcp.CallToolResult, canvasDataKeyOutput, error) {
	ctx = s.actorContext(ctx, req)
	if msg := validateDataKey(in.ID, in.Key); msg != "" {
		return errorResult(msg), canvasDataKeyOutput{}, nil
	}
	if in.Value == "" {
		return errorResult("value is required: one JSON document as JSON text (a string must be quoted, e.g. \"\\\"hello\\\"\")"), canvasDataKeyOutput{}, nil
	}
	if err := s.data.SetData(ctx, in.ID, in.Key, []byte(in.Value)); err != nil {
		return dataErrorResult(err), canvasDataKeyOutput{}, nil
	}
	return textResult(fmt.Sprintf("stored %s in the shared data of %s", in.Key, in.ID)),
		canvasDataKeyOutput{ID: in.ID, Key: in.Key}, nil
}

// ── tool: delete_canvas_data ────────────────────────────────────────────────

func (s *server) handleDeleteCanvasData(ctx context.Context, req *mcp.CallToolRequest, in canvasDataKeyInput) (*mcp.CallToolResult, canvasDataKeyOutput, error) {
	ctx = s.actorContext(ctx, req)
	if msg := validateDataKey(in.ID, in.Key); msg != "" {
		return errorResult(msg), canvasDataKeyOutput{}, nil
	}
	if err := s.data.DeleteData(ctx, in.ID, in.Key); err != nil {
		return dataErrorResult(err), canvasDataKeyOutput{}, nil
	}
	return textResult(fmt.Sprintf("deleted %s from the shared data of %s (if it was stored)", in.Key, in.ID)),
		canvasDataKeyOutput(in), nil
}

// ── shared helpers ──────────────────────────────────────────────────────────

// errInvalidCanvasID is the storage tools' refusal of a malformed canvas id.
// canvas.ValidateID's own error quotes the id back; this one names the
// grammar only, so no storage error carries a canvas id.
var errInvalidCanvasID = fmt.Errorf("%w: must be 1-128 characters of A-Z a-z 0-9 _ -, starting with a letter or digit", canvas.ErrInvalidID)

// validateDataKey checks a canvas id and storage key up front, so a bad one is
// a clear tool error before any request is built. The backend re-checks both
// (it is the choke point that keeps every path in the shared scope); this is
// for the message. Neither message echoes the id or the key.
func validateDataKey(id, key string) string {
	if canvas.ValidateID(id) != nil {
		return errInvalidCanvasID.Error()
	}
	if err := canvasdata.ValidateKey(key); err != nil {
		return err.Error()
	}
	return ""
}

// dataErrorResult turns a storage failure into a tool error. A hub refusal
// already reads "hub responded <status> <code>: <message>"; an invalid value
// gets a hint, since the commonest cause is an unquoted string.
func dataErrorResult(err error) *mcp.CallToolResult {
	msg := err.Error()
	var se *hubStorageError
	if errors.As(err, &se) && se.Code == "invalid_value" {
		msg += " (value must be one JSON document passed as JSON text; quote a string, e.g. \"\\\"text\\\"\")"
	}
	return errorResult(msg)
}

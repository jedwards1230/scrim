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
	capabilities(ctx context.Context, id string) (canvas.Capabilities, error)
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
		Description: "Read one value from a canvas's shared stored data as canonical JSON text. Use its key version (not a file version) as expected_version to replace or delete safely. Hub mode only.",
		Annotations: toolAnnotations("get_canvas_data", "Get canvas data", false, true),
	}, s.handleGetCanvasData)
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "set_canvas_data",
		Description: "Store one shared value (JSON text up to 64 KiB; quote strings). Keys are 1-128 characters of A-Z a-z 0-9 . _ : - starting with a letter or digit. Shared keys and named records together are capped at 25,000 records and 100 MB per canvas. Use create_only for a new key or expected_version from get_canvas_data to prevent a lost update. Omitting both is unconditional. Owner/admin only on a hub.",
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

func (s *server) handleListCanvasData(ctx context.Context, _ *mcp.CallToolRequest, in listCanvasDataInput) (*mcp.CallToolResult, listCanvasDataOutput, error) {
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
	Value   string `json:"value"`
	Version string `json:"version,omitempty"`
}

func (s *server) handleGetCanvasData(ctx context.Context, _ *mcp.CallToolRequest, in canvasDataKeyInput) (*mcp.CallToolResult, getCanvasDataOutput, error) {
	if msg := validateDataKey(in.ID, in.Key); msg != "" {
		return errorResult(msg), getCanvasDataOutput{}, nil
	}
	var version string
	val, err := s.data.GetData(context.WithValue(ctx, responseVersionKey{}, &version), in.ID, in.Key)
	if err != nil {
		return dataErrorResult(err), getCanvasDataOutput{}, nil
	}
	return textResult(string(val)), getCanvasDataOutput{ID: in.ID, Key: in.Key, Value: string(val), Version: version}, nil
}

// ── tool: set_canvas_data ───────────────────────────────────────────────────

type setCanvasDataInput struct {
	ExpectedVersion *string `json:"expected_version,omitempty" jsonschema:"unquoted key version from get_canvas_data; re-read and reconcile on 412"`
	CreateOnly      bool    `json:"create_only,omitempty" jsonschema:"refuse to replace an existing key; cannot combine with expected_version"`
	ID              string  `json:"id" jsonschema:"canvas id (required)"`
	Key             string  `json:"key" jsonschema:"key in the canvas's shared data (required)"`
	Value           string  `json:"value" jsonschema:"the value as JSON text: one JSON document up to 64 KiB, e.g. {\"theme\":\"dark\"}, [1,2], 42, true, or a quoted string \"\\\"hello\\\"\" (required)"`
}

type canvasDataKeyOutput struct {
	Version string `json:"version,omitempty"`
	ID      string `json:"id"`
	Key     string `json:"key"`
}

func (s *server) handleSetCanvasData(ctx context.Context, _ *mcp.CallToolRequest, in setCanvasDataInput) (*mcp.CallToolResult, canvasDataKeyOutput, error) {
	if msg := validateDataKey(in.ID, in.Key); msg != "" {
		return errorResult(msg), canvasDataKeyOutput{}, nil
	}
	if in.Value == "" {
		return errorResult("value is required: one JSON document as JSON text (a string must be quoted, e.g. \"\\\"hello\\\"\")"), canvasDataKeyOutput{}, nil
	}
	ctx, err := s.guardData(ctx, in.ID, in.ExpectedVersion, in.CreateOnly)
	if err != nil {
		return dataErrorResult(err), canvasDataKeyOutput{}, nil
	}
	var version string
	ctx = context.WithValue(ctx, responseVersionKey{}, &version)
	if err := s.data.SetData(ctx, in.ID, in.Key, []byte(in.Value)); err != nil {
		return dataErrorResult(err), canvasDataKeyOutput{}, nil
	}
	return textResult(fmt.Sprintf("stored %s in the shared data of %s", in.Key, in.ID)),
		canvasDataKeyOutput{ID: in.ID, Key: in.Key, Version: version}, nil
}

// ── tool: delete_canvas_data ────────────────────────────────────────────────

type deleteCanvasDataInput struct {
	ID              string  `json:"id" jsonschema:"canvas id (required)"`
	Key             string  `json:"key" jsonschema:"key in the canvas's shared data (required)"`
	ExpectedVersion *string `json:"expected_version,omitempty" jsonschema:"unquoted key version from get_canvas_data; re-read and reconcile on 412"`
}

func (s *server) handleDeleteCanvasData(ctx context.Context, _ *mcp.CallToolRequest, in deleteCanvasDataInput) (*mcp.CallToolResult, canvasDataKeyOutput, error) {
	if msg := validateDataKey(in.ID, in.Key); msg != "" {
		return errorResult(msg), canvasDataKeyOutput{}, nil
	}
	ctx, err := s.guardData(ctx, in.ID, in.ExpectedVersion, false)
	if err != nil {
		return dataErrorResult(err), canvasDataKeyOutput{}, nil
	}
	if err := s.data.DeleteData(ctx, in.ID, in.Key); err != nil {
		return dataErrorResult(err), canvasDataKeyOutput{}, nil
	}
	return textResult(fmt.Sprintf("deleted %s from the shared data of %s (if it was stored)", in.Key, in.ID)),
		canvasDataKeyOutput{ID: in.ID, Key: in.Key}, nil
}

type createOnlyKey struct{}

// Older hubs silently ignore conditional storage headers. Before sending a
// guarded mutation require the capability contract, not just an MCP upgrade.
func (s *server) guardData(ctx context.Context, id string, expected *string, createOnly bool) (context.Context, error) {
	if expected == nil && !createOnly {
		return ctx, nil
	}
	if expected != nil && (*expected == "" || createOnly) {
		return ctx, errors.New("use a nonempty expected_version or create_only, not both")
	}
	caps, err := s.data.capabilities(ctx, id)
	if err != nil {
		return ctx, fmt.Errorf("checking hub support for guarded storage: %w", err)
	}
	if !caps.Available[canvas.SharedStorage].Write {
		return ctx, errors.New("shared storage writes unavailable")
	}
	if createOnly {
		return context.WithValue(ctx, createOnlyKey{}, true), nil
	}
	return context.WithValue(ctx, expectedVersionKey{}, *expected), nil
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

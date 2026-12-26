package canvas

// A capability describes a caller's current access, never a bearer grant.
// Only capabilities the caller can use appear in the response. Discovery
// is advisory: every operation must still authorize its actual caller.
const (
	ViewerStorage = "storage.viewer"
	SharedStorage = "storage.shared"
	Comments      = "comments"
)

type Access struct {
	Write bool `json:"write"`
}

type Capabilities struct {
	Available map[string]Access `json:"available"`
}

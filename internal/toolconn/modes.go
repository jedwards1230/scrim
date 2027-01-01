package toolconn

import (
	"maps"
	"slices"
)

// Mode is what happens when a page a person allowed uses one of their tools.
type Mode string

// The modes. Each person picks theirs, for a group of tools and for single ones.
const (
	ModeAllow Mode = "allow" // it runs
	ModeAsk   Mode = "ask"   // it runs once they confirmed that very call
	ModeBlock Mode = "block" // no page can use it
)

func (m Mode) valid() bool { return m == ModeAllow || m == ModeAsk || m == ModeBlock }

// Modes are a person's settings for a server's two groups of tools: the ones it
// marks as only reading, and all others.
type Modes struct {
	Read  Mode `json:"read"`
	Write Mode `json:"write"`
}

// AvailableTool is a tool of an account's catalog, and what it is set to.
type AvailableTool struct {
	Name string `json:"name"`
	// ReadOnly is that the server marked it as only reading when its tools were
	// last listed.
	ReadOnly bool `json:"read_only"`
	// Mode is what counts, and Own the tool's own setting, if it has one.
	Mode Mode `json:"mode"`
	Own  Mode `json:"own,omitempty"`
}

// Writes reports whether a call may change something: whatever isn't marked as
// only reading.
func (t AvailableTool) Writes() bool { return !t.ReadOnly }

// groups are e's settings for the two groups. Until a person picks, what only
// reads runs, and everything else asks each time.
func (e registryEntry) groups() Modes {
	m := Modes{Read: ModeAllow, Write: ModeAsk}
	if e.ReadMode != "" {
		m.Read = e.ReadMode
	}
	if e.WriteMode != "" {
		m.Write = e.WriteMode
	}
	return m
}

// reads reports whether tool only reads, as far as the hub knows. A server with
// an operator's list offers nothing else. A tool from a catalog that is older
// than the distinction counts as one that writes, until it is listed again.
func (e registryEntry) reads(srv *Server, tool string) bool {
	if !srv.DiscoverTools {
		return true
	}
	_, ok := slices.BinarySearch(e.Reads, tool)
	return ok
}

// unsorted is that the hub doesn't know yet which of e's tools only read.
func (e registryEntry) unsorted(srv *Server) bool { return srv.DiscoverTools && e.Reads == nil }

func (e registryEntry) option(srv *Server, tool string) AvailableTool {
	t := AvailableTool{Name: tool, ReadOnly: e.reads(srv, tool), Own: e.Modes[tool]}
	groups := e.groups()
	switch {
	case t.Own == ModeAllow && e.unsorted(srv):
		// It may have been given to a tool that only read, when the operator's list
		// had nothing else. Listing the tools tells (list).
		t.Mode = ModeAsk
	case t.Own != "":
		t.Mode = t.Own
	case t.ReadOnly:
		t.Mode = groups.Read
	default:
		t.Mode = groups.Write
	}
	return t
}

// validModes checks what came from disk, and takes in the list of tools that
// were turned off, from before there were modes.
func (e *registryEntry) validModes() bool {
	if len(e.Modes)+len(e.Disabled) > 2*maxCatalogTools || !validCatalog(e.Disabled) || !validCatalog(e.Reads) ||
		e.ReadMode != "" && !e.ReadMode.valid() || e.WriteMode != "" && !e.WriteMode.valid() {
		return false
	}
	for tool, mode := range e.Modes {
		if !validToolName(tool) || !mode.valid() {
			return false
		}
	}
	for _, tool := range e.Disabled {
		e.setMode(tool, ModeBlock)
	}
	e.Disabled = nil
	return true
}

// setMode gives tool a setting of its own, or with "" none. It leaves the map
// of the entry that e was copied from alone.
func (e *registryEntry) setMode(tool string, mode Mode) {
	e.Modes = maps.Clone(e.Modes)
	if mode == "" {
		delete(e.Modes, tool)
		return
	}
	if e.Modes == nil {
		e.Modes = map[string]Mode{}
	}
	e.Modes[tool] = mode
}

// list replaces e's catalog. A tool that is gone, or that no longer only reads,
// loses its own leave to run: that was given to another tool than what may come
// under the name now. What restricts a tool stays.
func (e *registryEntry) list(srv *Server, names, reads []string) {
	before := *e
	e.Tools, e.Reads = names, nil
	if srv.DiscoverTools {
		e.Reads = reads
	}
	e.Modes = maps.Clone(e.Modes)
	maps.DeleteFunc(e.Modes, func(tool string, mode Mode) bool {
		_, here := slices.BinarySearch(names, tool)
		return mode == ModeAllow && (!here || !e.reads(srv, tool) && (before.unsorted(srv) || before.reads(srv, tool)))
	})
}

// SetToolMode gives one tool a setting of its own. With "", it follows its group
// again.
func (m *Manager) SetToolMode(c Caller, name, tool string, mode Mode) error {
	if mode != "" && !mode.valid() {
		return ErrInvalid
	}
	return m.setModes(c, name, mode == ModeAllow, func(e *registryEntry, srv *Server) (bool, error) {
		if !slices.Contains(e.names(srv), tool) || !validToolName(tool) {
			return false, ErrUnknown
		}
		if e.Modes[tool] == mode {
			return false, nil
		}
		e.setMode(tool, mode)
		if len(e.Modes) > maxCatalogTools {
			// Make room among the tools that are gone, never by refusing.
			maps.DeleteFunc(e.Modes, func(n string, _ Mode) bool { return !slices.Contains(e.names(srv), n) })
		}
		return true, nil
	})
}

// SetGroupMode sets all tools of a group that have no setting of their own: the
// ones that only read, or the others.
func (m *Manager) SetGroupMode(c Caller, name string, reads bool, mode Mode) error {
	if !mode.valid() {
		return ErrInvalid
	}
	return m.setModes(c, name, false, func(e *registryEntry, _ *Server) (bool, error) {
		now, set := e.groups().Write, &e.WriteMode
		if reads {
			now, set = e.groups().Read, &e.ReadMode
		}
		*set = mode
		return now != mode, nil
	})
}

// setModes saves a change to one server's settings. What a person had confirmed
// but not run, and the calls under way, go with the old ones. Which pages they
// allowed stays: a page never decides what it may do without asking. Only what
// loosens a tool has to fit the account's share of the file (limited).
func (m *Manager) setModes(c Caller, name string, limited bool, change func(*registryEntry, *Server) (bool, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.admitChangeLocked(c, name); err != nil {
		return err
	}
	srv, err := m.serverLocked(c.Subject, name)
	if err != nil {
		return err
	}
	e := m.entry(c.Subject, srv)
	changed, err := change(&e, srv)
	if err != nil || !changed {
		return err
	}
	e.Revision = newEpoch()
	if err := m.registry.put(c.Subject, name, &e, limited); err != nil {
		return err
	}
	m.cancelCalls(c.Subject, name)
	return nil
}

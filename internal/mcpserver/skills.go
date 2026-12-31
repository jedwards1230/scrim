package mcpserver

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jedwards1230/scrim/internal/mcpserver/skill"
)

// scrim serves its agent skill (package skill) three ways, because clients
// differ in what they support:
//
//   - The MCP Skills extension (SEP-2640), for clients that load skills
//     themselves: skills/list and skills/get, with the files as skill://
//     resources.
//   - The guide tool, which returns the same files to any client.
//   - The server's instructions, which point a client without the extension at
//     the guide tool.
//
// go-sdk v1.9.1 has no Skills support, so the two methods are registered as
// custom ones. Its extensions/skills package replaces the wire types and
// handlers below once a release has it.

const skillsExtension = "io.modelcontextprotocol/skills"

type skillFile struct {
	URI    string `json:"uri"`
	Digest string `json:"digest"`
	Size   int    `json:"size"`
}

// skillEntry describes one skill. Frontmatter must equal SKILL.md's, field for
// field, and Resources must list every file: a client refuses the skill
// otherwise.
type skillEntry struct {
	URI         string            `json:"uri"`
	Frontmatter map[string]string `json:"frontmatter"`
	Resources   []skillFile       `json:"resources"`
}

// skillResult is what protocol 2026-07-28 requires on both results.
type skillResult struct {
	mcp.ResultBase
	mcp.Cacheable
	ResultType string `json:"resultType"`
}

type listSkillsParams struct {
	mcp.ParamsBase
	Cursor string `json:"cursor,omitempty"`
}

type listSkillsResult struct {
	skillResult
	Skills []skillEntry `json:"skills"`
}

type getSkillParams struct {
	mcp.ParamsBase
	URI string `json:"uri"`
}

type getSkillResult struct {
	skillResult
	Skill skillEntry `json:"skill"`
}

func completeSkillResult() skillResult {
	// The skill is the same for every caller. TTL 0: a client checks again
	// instead of trusting a copy from before an upgrade.
	return skillResult{ResultType: "complete", Cacheable: mcp.Cacheable{CacheScope: "public"}}
}

func canvasSkill() skillEntry {
	e := skillEntry{
		URI:         skill.URI(skill.Main),
		Frontmatter: map[string]string{"name": skill.Name, "description": skill.Description},
	}
	for _, f := range skill.Files {
		e.Resources = append(e.Resources, skillFile{URI: f.URI(), Digest: f.Digest(), Size: len(f.Text)})
	}
	return e
}

// serverOptions advertises the Skills extension and carries the instructions.
func serverOptions(local bool) *mcp.ServerOptions {
	caps := &mcp.ServerCapabilities{}
	caps.AddExtension(skillsExtension, nil)
	return &mcp.ServerOptions{Instructions: instructions(local), Capabilities: caps}
}

// instructions is what a client puts in front of the model at the start of a
// session. Claude Code cuts it at 4,096 characters.
func instructions(local bool) string {
	where := "This server works on a shared hub: a canvas belongs to a person and is private until shared."
	if local {
		where = "This server works on the machine it runs on: canvas URLs usually open only there, and push publishes a canvas to a hub."
	}
	return "scrim shows the user something visual in their browser: a page, mockup, diagram, chart, small game, or a rendered markdown, code or log file. " +
		"It serves files at a URL that reloads as you write them. " + where + "\n\n" +
		"Before you create or edit a canvas, read scrim's guide once per session. If your client lists the skill " + skill.Name +
		" from this server, load that. Otherwise call the guide tool with no arguments, then pass file for each reference file it tells you to read. Don't do both.\n\n" +
		"For embedded previews, prefer one document without nested frames or runtime imports of sibling JavaScript modules.\n\n" +
		"Always put the canvas's URL in your reply to the user. Don't use scrim for an existing web project that has its own dev server."
}

func registerSkill(srv *mcp.Server) error {
	for _, f := range skill.Files {
		res := &mcp.Resource{URI: f.URI(), Name: f.Path, MIMEType: skill.MIMEType, Size: int64(len(f.Text))}
		if f.Path == skill.Main {
			res.Name, res.Description = skill.Name, skill.Description
		}
		srv.AddResource(res, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: f.URI(), MIMEType: skill.MIMEType, Text: f.Text}}}, nil
		})
	}

	entry := canvasSkill()
	if err := mcp.AddReceivingCustomMethod(srv, "skills/list",
		func(context.Context, *mcp.ServerSession, *listSkillsParams) (*listSkillsResult, error) {
			return &listSkillsResult{skillResult: completeSkillResult(), Skills: []skillEntry{entry}}, nil
		}); err != nil {
		return err
	}
	if err := mcp.AddReceivingCustomMethod(srv, "skills/get",
		func(_ context.Context, _ *mcp.ServerSession, p *getSkillParams) (*getSkillResult, error) {
			if p == nil || p.URI != entry.URI {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "unknown skill"}
			}
			return &getSkillResult{skillResult: completeSkillResult(), Skill: entry}, nil
		}); err != nil {
		return err
	}

	mcp.AddTool(srv, &mcp.Tool{
		Name: "guide",
		Description: "Read scrim's guide: how to build a page, mockup, diagram, chart, game or rendered file as a canvas and show it to the user. " +
			"Call it with no arguments before the first add, post_file or write_file of a session, unless you already loaded this server's " + skill.Name + " skill, which is the same text. " +
			"Then call it with file for each reference file the guide tells you to read.",
		Annotations: toolAnnotations("guide", "Read the scrim guide", false, true),
	}, handleGuide)
	return nil
}

// ── tool: guide ─────────────────────────────────────────────────────────────

type guideInput struct {
	File string `json:"file,omitempty" jsonschema:"a file the guide names, e.g. references/canvas-design.md; omit for the guide itself"`
}

func handleGuide(_ context.Context, _ *mcp.CallToolRequest, in guideInput) (*mcp.CallToolResult, any, error) {
	if in.File == "" {
		in.File = skill.Main
	}
	f, ok := skill.Get(in.File)
	if !ok {
		names := make([]string, len(skill.Files))
		for i, f := range skill.Files {
			names[i] = f.Path
		}
		return errorResult(fmt.Sprintf("no guide file %q; the files are %s", in.File, strings.Join(names, ", "))), nil, nil
	}
	return textResult(f.Text), nil, nil
}

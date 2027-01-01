// Package tools builds Pedro's chat tools from JSON call templates in
// configs/tools/. Each template is validated by kei/calltemplate, converted
// to a toolspec.ToolSpec, and bound to an in-process handler. The bound
// tools are pedro.SpecTools: the agent registers their specs with kei-proxy
// and every call goes through the audited, Kei-governed tool client.
//
// Every tool here is read-only; a template whose permission is not a read
// is a load error.
package tools

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/Soypete/twitch-llm-bot/internal/pedro"
	"github.com/haikeilabs/agentware/go/kei/calltemplate"
	aw "github.com/haikeilabs/agentware/go/tools"
	"github.com/haikeilabs/agentware/go/toolspec"
)

// InProcessConnectorID is the binding.connector_id every Pedro template
// carries. Pedro's tools run inside the bot, not through a Kei connector,
// but calltemplate requires a connector ID; this named placeholder marks
// the template as in-process. The loader rebinds the converted spec to a
// harness_executor route (see Catalog).
//
// TODO(owner): confirm how Kei expects in-process tools to be bound.
const InProcessConnectorID = "pedro-in-process"

// InProcessAgentID is the agent ID handed to calltemplate.ToToolSpecs. It
// only appears on the connector binding the loader replaces.
const InProcessAgentID = "pedro-twitch"

// HarnessExecutorName is the harness_executor.executor of every Pedro tool
// in the manifest sent to kei-proxy.
const HarnessExecutorName = "pedro"

// Handler executes one tool call. It is the in-process implementation a
// template is bound to.
type Handler interface {
	Execute(ctx context.Context, args map[string]any) (*aw.Result, error)
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(ctx context.Context, args map[string]any) (*aw.Result, error)

// Execute calls f.
func (f HandlerFunc) Execute(ctx context.Context, args map[string]any) (*aw.Result, error) {
	return f(ctx, args)
}

// Catalog is the validated set of tool specs loaded from templates.
type Catalog struct {
	specs map[string]toolspec.ToolSpec
}

// LoadCatalog reads every *.json template file in dir (in name order) and
// builds a Catalog from them. Other files (the GitHub allowlist) are
// ignored.
func LoadCatalog(dir string) (*Catalog, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil {
		return nil, fmt.Errorf("tools: list templates in %s: %w", dir, err)
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("tools: no *.json templates in %s", dir)
	}
	sort.Strings(paths)
	var all []calltemplate.Template
	for _, p := range paths {
		tpls, err := calltemplate.LoadFile(p)
		if err != nil {
			return nil, fmt.Errorf("tools: %w", err)
		}
		all = append(all, tpls...)
	}
	return NewCatalog(all)
}

// NewCatalog validates templates for in-process, read-only use and
// converts them to specs. Each template must bind InProcessConnectorID with
// no provider transport, and its permission must be a read. The converted
// connector route is replaced by a harness_executor route, which manifest
// v4 accepts without an execution plan; connector-only fields
// (required_capabilities) are dropped with it.
//
// A template's permission (for example "github.repo.read") does not reach
// Kei: today it only sets the spec's operation class, from its ".read"
// suffix. Kei authorizes on service, source, operation class and route.
// Until the owner decides how Kei binds in-process tools, the permission
// must still be "<service>.<noun>.read" with <service> the template's own
// service, so a template cannot claim another service's permission.
// TODO(owner): confirm how Kei should bind in-process tools (see
// InProcessConnectorID).
func NewCatalog(templates []calltemplate.Template) (*Catalog, error) {
	for _, t := range templates {
		if t.Binding == nil || t.Binding.ConnectorID != InProcessConnectorID {
			return nil, fmt.Errorf("tools: template %q must bind connector_id %q", t.Name, InProcessConnectorID)
		}
		if t.Binding.Transport != nil {
			return nil, fmt.Errorf("tools: template %q is in-process and must not declare a transport", t.Name)
		}
		if err := checkPermission(t); err != nil {
			return nil, err
		}
	}
	specs, err := calltemplate.ToToolSpecs(templates, InProcessAgentID)
	if err != nil {
		return nil, fmt.Errorf("tools: %w", err)
	}
	c := &Catalog{specs: make(map[string]toolspec.ToolSpec, len(specs))}
	for _, s := range specs {
		if s.OperationClass != "read" {
			return nil, fmt.Errorf("tools: template %q is %q; Pedro's chat tools are read-only", s.Name, s.OperationClass)
		}
		if _, dup := c.specs[s.Name]; dup {
			return nil, fmt.Errorf("tools: duplicate template %q", s.Name)
		}
		s.Route = &toolspec.Route{HarnessExecutor: &toolspec.HarnessExecutor{
			Executor:     HarnessExecutorName,
			Registration: s.Name,
		}}
		s.RequiredCapabilities = nil
		s.ResourceTypes = nil
		c.specs[s.Name] = s
	}
	return c, nil
}

// readPermission is "<service>.<noun>.read".
var readPermission = regexp.MustCompile(`^([a-z0-9_]+)\.[a-z0-9_]+\.read$`)

// checkPermission requires t.Permission to be "<service>.<noun>.read" for
// t's own service. It maps nothing to a Kei capability.
func checkPermission(t calltemplate.Template) error {
	m := readPermission.FindStringSubmatch(t.Permission)
	if m == nil || t.Service == "" || m[1] != t.Service {
		return fmt.Errorf("tools: template %q permission %q must be %q.<noun>.read (Pedro's chat tools are read-only)", t.Name, t.Permission, t.Service)
	}
	return nil
}

// Names lists the template names in the catalog, sorted.
func (c *Catalog) Names() []string {
	return slices.Sorted(maps.Keys(c.specs))
}

// Spec returns the spec for name.
func (c *Catalog) Spec(name string) (toolspec.ToolSpec, bool) {
	s, ok := c.specs[name]
	return s, ok
}

// enum is the sorted enum of the string parameter param of the named template.
func (c *Catalog) enum(name, param string) ([]string, error) {
	spec, ok := c.specs[name]
	if !ok {
		return nil, fmt.Errorf("tools: no template named %q", name)
	}
	props, _ := spec.Parameters["properties"].(map[string]any)
	prop, _ := props[param].(map[string]any)
	raw, ok := prop["enum"].([]any)
	if !ok {
		return nil, fmt.Errorf("tools: %s parameter %q needs an enum", name, param)
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("tools: the enum of %s parameter %q must be strings", name, param)
		}
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

// Bind binds the template name to handler. The tool's name, description
// and input schema come from the template; its behaviour from handler.
func (c *Catalog) Bind(name string, handler Handler) (pedro.SpecTool, error) {
	spec, ok := c.specs[name]
	if !ok {
		return nil, fmt.Errorf("tools: no template named %q", name)
	}
	if handler == nil {
		return nil, fmt.Errorf("tools: template %q has no handler", name)
	}
	if f, ok := handler.(HandlerFunc); ok && f == nil {
		return nil, fmt.Errorf("tools: template %q has a nil HandlerFunc", name)
	}
	return &templateTool{spec: spec, handler: handler}, nil
}

// templateTool is a template bound to an in-process handler.
type templateTool struct {
	spec    toolspec.ToolSpec
	handler Handler
}

var (
	_ pedro.SpecTool  = (*templateTool)(nil)
	_ aw.ExtendedTool = (*templateTool)(nil)
)

func (t *templateTool) Name() string                { return t.spec.Name }
func (t *templateTool) Description() string         { return t.spec.Description }
func (t *templateTool) InputSchema() map[string]any { return t.spec.Parameters }
func (t *templateTool) Examples() []aw.ToolExample  { return nil }
func (t *templateTool) ToolSpec() toolspec.ToolSpec { return t.spec }
func (t *templateTool) Execute(ctx context.Context, args map[string]any) (*aw.Result, error) {
	return t.handler.Execute(ctx, args)
}

// fail is an unsuccessful tool result. The agent replaces its text with a
// generic message before the model sees it; the detail stays in the logs.
func fail(msg string) *aw.Result {
	return &aw.Result{Success: false, Error: msg}
}

// stringArg returns args[key] as a trimmed string.
func stringArg(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return strings.TrimSpace(s)
}

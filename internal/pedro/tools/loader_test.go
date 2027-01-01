package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/haikeilabs/agentware/go/kei/calltemplate"
	aw "github.com/haikeilabs/agentware/go/tools"
	"github.com/haikeilabs/agentware/go/toolspec"
)

// repoConfigs is the repo's configs directory, relative to this package.
var repoConfigs = filepath.Join("..", "..", "..", "configs")

func repoCatalog(t *testing.T) *Catalog {
	t.Helper()
	c, err := LoadCatalog(filepath.Join(repoConfigs, "tools"))
	if err != nil {
		t.Fatalf("LoadCatalog(configs/tools) error = %v", err)
	}
	return c
}

func TestLoadCatalog_repoTemplates(t *testing.T) {
	c := repoCatalog(t)
	want := []string{GitHubReadName, HistorySearchName, InfoLookupName, ResearchName, WebSearchName}
	if got := c.Names(); !slices.Equal(got, want) {
		t.Fatalf("Names() = %v, want %v", got, want)
	}
	var specs []toolspec.ToolSpec
	for _, name := range c.Names() {
		s, _ := c.Spec(name)
		if s.OperationClass != "read" {
			t.Errorf("%s: operation class %q, want read", name, s.OperationClass)
		}
		if s.Route == nil || s.Route.HarnessExecutor == nil || s.Route.ConnectorBinding != nil {
			t.Errorf("%s: route %+v, want a harness_executor route", name, s.Route)
		} else if s.Route.HarnessExecutor.Registration != name || s.Route.HarnessExecutor.Executor != HarnessExecutorName {
			t.Errorf("%s: harness executor %+v", name, s.Route.HarnessExecutor)
		}
		if s.Parameters["additionalProperties"] != false {
			t.Errorf("%s: schema must be closed", name)
		}
		specs = append(specs, s)
	}
	// The specs must serialize as the v4 manifest SocketRegistrar sends.
	raw, err := toolspec.MarshalManifestV4(specs, toolspec.SyncModeReplace)
	if err != nil {
		t.Fatalf("MarshalManifestV4() error = %v", err)
	}
	if _, err := toolspec.ParseManifestV4(raw); err != nil {
		t.Fatalf("ParseManifestV4() error = %v", err)
	}
}

func template(name, permission, connector string) calltemplate.Template {
	tpl := calltemplate.Template{
		Schema:      "kei.tool-definition/v1",
		Name:        name,
		Description: "test",
		Service:     "a",
		Permission:  permission,
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
	if connector != "" {
		tpl.Binding = &calltemplate.Binding{ConnectorID: connector}
	}
	return tpl
}

func TestNewCatalog_rejects(t *testing.T) {
	tests := []struct {
		name    string
		tpls    []calltemplate.Template
		wantErr string
	}{
		{name: "write permission", tpls: []calltemplate.Template{template("a_tool", "a.tool.write", InProcessConnectorID)}, wantErr: "read-only"},
		{name: "two-part permission", tpls: []calltemplate.Template{template("a_tool", "a.read", InProcessConnectorID)}, wantErr: "permission"},
		{name: "another service's permission", tpls: []calltemplate.Template{template("a_tool", "github.repo.read", InProcessConnectorID)}, wantErr: "permission"},
		{name: "no service", tpls: func() []calltemplate.Template {
			tpl := template("a_tool", "a.tool.read", InProcessConnectorID)
			tpl.Service = ""
			return []calltemplate.Template{tpl}
		}(), wantErr: "permission"},
		{name: "no binding", tpls: []calltemplate.Template{template("a_tool", "a.tool.read", "")}, wantErr: "connector_id"},
		{name: "other connector", tpls: []calltemplate.Template{template("a_tool", "a.tool.read", "github")}, wantErr: "connector_id"},
		{name: "duplicate", tpls: []calltemplate.Template{template("a_tool", "a.tool.read", InProcessConnectorID), template("a_tool", "a.tool.read", InProcessConnectorID)}, wantErr: "duplicate"},
		{name: "transport", tpls: func() []calltemplate.Template {
			tpl := template("a_tool", "a.tool.read", InProcessConnectorID)
			tpl.Binding.Transport = &calltemplate.Transport{Method: "GET", URLTemplate: "https://example.com"}
			return []calltemplate.Template{tpl}
		}(), wantErr: "transport"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewCatalog(tt.tpls)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("NewCatalog() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestLoadCatalog_emptyDir(t *testing.T) {
	if _, err := LoadCatalog(t.TempDir()); err == nil {
		t.Fatal("LoadCatalog(empty) error = nil")
	}
}

func TestBind(t *testing.T) {
	c := repoCatalog(t)
	if _, err := c.Bind("nope", HandlerFunc(nil)); err == nil {
		t.Error("Bind(unknown) error = nil")
	}
	if _, err := c.Bind(InfoLookupName, nil); err == nil {
		t.Error("Bind(nil handler) error = nil")
	}
	if _, err := c.Bind(InfoLookupName, HandlerFunc(nil)); err == nil {
		t.Error("Bind(typed-nil HandlerFunc) error = nil")
	}
	tool, err := c.Bind(InfoLookupName, HandlerFunc(func(context.Context, map[string]any) (*aw.Result, error) {
		return &aw.Result{Success: true, Output: "x"}, nil
	}))
	if err != nil {
		t.Fatalf("Bind() error = %v", err)
	}
	ext, ok := tool.(aw.ExtendedTool)
	if !ok {
		t.Fatal("bound tool is not an ExtendedTool")
	}
	spec, _ := c.Spec(InfoLookupName)
	if tool.Name() != spec.Name || tool.Description() != spec.Description || ext.InputSchema()["type"] != "object" {
		t.Error("bound tool does not expose the template's name, description and schema")
	}
	if got := tool.ToolSpec(); got.Name != InfoLookupName {
		t.Errorf("ToolSpec().Name = %q", got.Name)
	}
	res, err := tool.Execute(context.Background(), nil)
	if err != nil || !res.Success || res.Output != "x" {
		t.Errorf("Execute() = %+v, %v", res, err)
	}
}

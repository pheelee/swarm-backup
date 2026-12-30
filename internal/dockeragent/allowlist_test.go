package dockeragent

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestRawDockerCallsAreReadOnlyAllowListed(t *testing.T) {
	allowed := map[string]bool{
		"Info": true, "VolumeList": true, "VolumeInspect": true,
		"ContainerList": true, "ContainerInspect": true,
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if len(name) >= 8 && name[len(name)-8:] == "_test.go" {
			continue
		}
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, source, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			method, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			receiver, ok := method.X.(*ast.SelectorExpr)
			if !ok || receiver.Sel.Name != "raw" {
				return true
			}
			if (method.Sel.Name == "VolumeRemove" || method.Sel.Name == "VolumeCreate" ||
				method.Sel.Name == "ContainerRemove") &&
				filepath.Base(name) == "relabel.go" {
				return true
			}
			if !allowed[method.Sel.Name] {
				t.Errorf("raw Docker method %q is not on the read-only allow-list", method.Sel.Name)
			}
			return true
		})
	}
}

func TestAgentDoesNotImportRawDockerClient(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "agent", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, source, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imported := range file.Imports {
			importPath, err := strconv.Unquote(imported.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			if importPath == "github.com/docker/docker/client" {
				t.Errorf("agent file %s imports the unrestricted Docker client", name)
			}
		}
	}
}

// Package apidoc publishes the contract of the API, joined from the part that each module
// writes in its openapi.json: as an OpenAPI document for programs, and as a page for people.
package apidoc

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/web"
)

//go:embed base.json developers.html
var files embed.FS

type object = map[string]any

// Join returns the OpenAPI document of modules, served at publicURL.
func Join(modules []module.Module, publicURL string) (map[string]any, error) {
	raw, err := files.ReadFile("base.json")
	if err != nil {
		return nil, err
	}
	var doc object
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	doc["info"].(object)["title"] = web.Product + " API"
	doc["servers"] = []any{object{"url": publicURL}}
	for _, m := range modules {
		if m.OpenAPI == nil {
			continue
		}
		var part object
		if err := json.Unmarshal(m.OpenAPI, &part); err != nil {
			return nil, fmt.Errorf("openapi.json of %s: %w", m.Name, err)
		}
		if err := merge(doc, part); err != nil {
			return nil, fmt.Errorf("openapi.json of %s: %w", m.Name, err)
		}
	}
	paths, _ := doc["paths"].(object)
	for _, item := range paths {
		item.(object)["parameters"] = []any{object{"$ref": "#/components/parameters/Company"}}
		for method, operation := range item.(object) {
			if method != "parameters" {
				// Errors look the same everywhere, so no module repeats them.
				operation.(object)["responses"].(object)["default"] = object{"$ref": "#/components/responses/Error"}
			}
		}
	}
	return doc, nil
}

func merge(into, part object) error {
	for name, value := range part {
		inner, both := into[name].(object)
		more, ok := value.(object)
		switch {
		case into[name] == nil:
			into[name] = value
		case both && ok:
			if err := merge(inner, more); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%q is already defined by another module", name)
		}
	}
	return nil
}

// Module serves the contract of the others.
func Module(modules []module.Module) module.Module {
	return module.Module{Name: "apidoc", Routes: func(d module.Deps) []httpapi.Route {
		doc, err := Join(modules, d.PublicURL)
		if err != nil {
			panic(err) // embedded at build time, and a test joins all of them
		}
		page, v := web.Page(files, "developers.html"), describe(doc, d.PublicURL)
		return []httpapi.Route{
			{Pattern: "GET /v1/openapi.json", Access: httpapi.Public, Handler: func(w http.ResponseWriter, _ *http.Request) {
				httpapi.WriteJSON(w, http.StatusOK, doc)
			}},
			{Pattern: "GET /developers", Access: httpapi.Public, Handler: func(w http.ResponseWriter, r *http.Request) {
				web.Render(w, r, http.StatusOK, page, v)
			}},
		}
	}}
}

type operation struct{ Method, Path, Summary, Description, Request, Status, Response string }

type page struct {
	URL        string
	Operations []operation
	Events     []operation
}

func describe(doc object, publicURL string) page {
	p := page{URL: publicURL}
	paths, _ := doc["paths"].(object)
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		for _, method := range []string{"get", "post", "put", "patch", "delete"} {
			if o, ok := paths[path].(object)[method].(object); ok {
				p.Operations = append(p.Operations, read(o, strings.ToUpper(method), path))
			}
		}
	}
	events, _ := doc["webhooks"].(object)
	for _, name := range slices.Sorted(maps.Keys(events)) {
		p.Events = append(p.Events, read(events[name].(object)["post"].(object), "", name))
	}
	return p
}

func read(o object, method, path string) operation {
	text := func(name string) string { s, _ := o[name].(string); return s }
	op := operation{Method: method, Path: path, Summary: text("summary"), Description: text("description"), Request: example(o["requestBody"])}
	responses, _ := o["responses"].(object)
	for status, response := range responses {
		if e := example(response); e != "" {
			op.Status, op.Response = status, e
		}
	}
	return op
}

func example(message any) string {
	m, _ := message.(object)
	content, _ := m["content"].(object)
	media, _ := content["application/json"].(object)
	if media["example"] == nil {
		return ""
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(media["example"]) // it was JSON a moment ago
	return out.String()
}

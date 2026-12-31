// Package web renders the HTML pages. Modules bring the content, this package the frame,
// the stylesheet and the security headers. A page may load a script only from this server.
package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"html/template"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"path"

	"github.com/chetto1983/basalgo/internal/auth"
)

// Product is the name people read on pages and in emails.
const Product = "Basalgo"

//go:embed layout.html error.html app.css
var files embed.FS

// Stylesheet is the look of every page.
var Stylesheet = NewAsset(files, "app.css")

var layout = template.Must(template.New("layout.html").
	Funcs(template.FuncMap{"product": func() string { return Product }, "stylesheet": func() string { return Stylesheet.Path }}).
	ParseFS(files, "layout.html"))

var errorPage = Page(files, "error.html")

// Asset is a file that pages load. Its path changes with the content, so browsers may keep it
// forever.
type Asset struct {
	Path      string
	mediaType string
	content   []byte
}

// NewAsset reads an embedded file.
func NewAsset(files fs.FS, name string) Asset {
	content, err := fs.ReadFile(files, name)
	if err != nil {
		panic(err) // embedded at build time
	}
	sum := sha256.Sum256(content)
	extension := path.Ext(name)
	return Asset{"/static/" + hex.EncodeToString(sum[:8]) + extension, mime.TypeByExtension(extension), content}
}

func (a Asset) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", a.mediaType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(a.content)
}

// Page parses one page inside the common frame. The file defines "title" and
// "main", and may define "head".
func Page(files fs.FS, name string) *template.Template {
	return template.Must(template.Must(layout.Clone()).ParseFS(files, name))
}

type view struct {
	User *auth.Principal
	Data any
}

// Render answers with a page.
func Render(w http.ResponseWriter, r *http.Request, status int, page *template.Template, data any) {
	var body bytes.Buffer
	if err := page.Execute(&body, view{User: auth.From(r.Context()), Data: data}); err != nil {
		slog.Error("render page", "page", page.Name(), "error", err)
		http.Error(w, "Internal error.", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	// Without no-transform Cloudflare hides every email address in the page behind a script of its
	// own, which the policy below refuses.
	h.Set("Cache-Control", "no-store, no-transform")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

// Error answers with a page that says what happened.
func Error(w http.ResponseWriter, r *http.Request, status int, message string) {
	Render(w, r, status, errorPage, struct{ Title, Message string }{http.StatusText(status), message})
}

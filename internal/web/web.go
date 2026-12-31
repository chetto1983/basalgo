// Package web renders the HTML pages. Modules bring the content, this package the frame,
// the stylesheet and the security headers. No page needs JavaScript, and none is allowed.
package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"

	"github.com/chetto1983/basalgo/internal/auth"
)

// Product is the name people read on pages and in emails.
const Product = "Basalgo"

//go:embed layout.html error.html app.css
var files embed.FS

var stylesheet = must(files.ReadFile("app.css"))

// StylesheetPath changes with the content, so browsers may keep the file forever.
var StylesheetPath = "/static/" + digest(stylesheet) + ".css"

var layout = template.Must(template.New("layout.html").
	Funcs(template.FuncMap{"product": func() string { return Product }, "stylesheet": func() string { return StylesheetPath }}).
	ParseFS(files, "layout.html"))

var errorPage = Page(files, "error.html")

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err) // embedded at build time
	}
	return b
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// Page parses one page inside the common frame. The file defines "title" and "main".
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
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

// Error answers with a page that says what happened.
func Error(w http.ResponseWriter, r *http.Request, status int, message string) {
	Render(w, r, status, errorPage, struct{ Title, Message string }{http.StatusText(status), message})
}

// Stylesheet serves StylesheetPath.
func Stylesheet(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(stylesheet)
}

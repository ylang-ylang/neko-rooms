package utils

import (
	"bytes"
	_ "embed"
	"html/template"
	"net/http"
)

//go:embed swal2.html
var swal2Template string

func Swal2Response(w http.ResponseWriter, body string) {
	Swal2ResponseWithStatus(w, http.StatusOK, body)
}

func Swal2ResponseWithStatus(w http.ResponseWriter, statusCode int, body string) {
	w.Header().Set("Content-Type", "text/html")

	tmpl, err := template.New("main").Parse(swal2Template)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var buf bytes.Buffer
	err = tmpl.Execute(&buf, map[string]any{
		"Body": template.HTML(body),
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(statusCode)
	_, _ = w.Write(buf.Bytes())
}

package main

import (
	"embed"
	"html/template"
	"regexp"
	"time"
)

//go:embed templates/*.html static/styles.css
var embeddedAssets embed.FS

var imageDatePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T`)

func parseEmbeddedTemplate(name, path string, funcs template.FuncMap) *template.Template {
	content, err := embeddedAssets.ReadFile(path)
	if err != nil {
		panic(err)
	}
	return template.Must(template.New(name).Funcs(funcs).Parse(string(content)))
}

var errorPage = parseEmbeddedTemplate("error", "templates/error.html", nil)

var browseTemplate = parseEmbeddedTemplate("browse", "templates/browse.html", template.FuncMap{
	"repositoryURL":   repositoryURL,
	"tagURL":          tagURL,
	"deleteActionURL": deleteActionURL,
	"imageDate": func(value string) string {
		if !imageDatePattern.MatchString(value) {
			return value
		}
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return value
		}
		return parsed.UTC().Format("2006-01-02 15:04:05 UTC")
	},
})

var deleteConfirmationTemplate = parseEmbeddedTemplate("delete-confirmation", "templates/delete-confirmation.html", template.FuncMap{
	"tagURL":          tagURL,
	"deleteActionURL": deleteActionURL,
})

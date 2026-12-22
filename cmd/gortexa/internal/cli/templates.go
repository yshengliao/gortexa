package cli

import (
	"bytes"
	"embed"
	"fmt"
	"text/template"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// tmplData parameterizes the proto/logic code templates. Names are derived once
// (see parseTarget) so every artifact agrees on casing.
type tmplData struct {
	FrameworkModule bool   // use the released module for framework packages
	Module          string // go module path, e.g. github.com/acme/app
	Domain          string // proto package domain, e.g. billing
	Version         string // proto package version, e.g. v1
	GoPkg           string // generated package alias, e.g. billingv1
	Entity          string // CamelCase entity, e.g. Invoice
	Snake           string // snake_case entity, e.g. invoice
	Plural          string // CamelCase plural, e.g. Invoices
	PluralSnake     string // snake_case plural, e.g. invoices
	Namespace       string // project proto namespace, e.g. shop; empty in pre-v0.28 projects
}

func (d tmplData) FrameworkPath() string {
	if d.FrameworkModule {
		return layoutModule
	}
	return d.Module
}

// ProtoPackage is the generated service's proto package. It carries the
// project's namespace so two projects scaffolded from gortexa can be linked into
// one binary: protobuf's global registry is keyed on the package's full names.
// Projects with no manifest predate the namespace and keep the flat form.
func (d tmplData) ProtoPackage() string {
	if d.Namespace == "" {
		return d.Domain + "." + d.Version
	}
	return d.Namespace + "." + d.Domain + "." + d.Version
}

// GenDir is the slash-separated path of the generated package, relative to
// proto/ and gen/. It mirrors ProtoPackage so buf's PACKAGE_DIRECTORY_MATCH
// holds, and is the other half of the registry key — the proto file path.
func (d tmplData) GenDir() string {
	if d.Namespace == "" {
		return d.Domain + "/" + d.Version
	}
	return d.Namespace + "/" + d.Domain + "/" + d.Version
}

// renderTemplate executes an embedded template with "[[" "]]" delimiters so the
// many literal "{ }" braces in proto/Go source pass through untouched.
func renderTemplate(name string, d tmplData) ([]byte, error) {
	src, err := templatesFS.ReadFile("templates/" + name)
	if err != nil {
		return nil, err
	}
	t, err := template.New(name).Delims("[[", "]]").Parse(string(src))
	if err != nil {
		return nil, fmt.Errorf("parse template %s: %w", name, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, d); err != nil {
		return nil, fmt.Errorf("execute template %s: %w", name, err)
	}
	return buf.Bytes(), nil
}

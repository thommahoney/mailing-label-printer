package main

import (
	"slices"

	"github.com/OpenPrinting/goipp"
)

var (
	charsetAttr  = attr("attributes-charset", goipp.TagCharset, "utf-8")
	languageAttr = attr("attributes-natural-language", goipp.TagLanguage, "en")
)

func attr(name string, tag goipp.Tag, values ...string) goipp.Attribute {
	a := goipp.Attribute{Name: name}
	for _, v := range values {
		a.Values.Add(tag, goipp.String(v))
	}
	return a
}

func ints(name string, tag goipp.Tag, values ...int) goipp.Attribute {
	a := goipp.Attribute{Name: name}
	for _, v := range values {
		a.Values.Add(tag, goipp.Integer(v))
	}
	return a
}

func strs(attrs goipp.Attributes, name string) []string {
	var out []string
	for _, a := range attrs {
		if a.Name == name {
			for _, v := range a.Values {
				switch s := v.V.(type) {
				case goipp.String:
					out = append(out, string(s))
				case goipp.TextWithLang:
					out = append(out, s.Text)
				}
			}
		}
	}
	return out
}

func str(attrs goipp.Attributes, name string) string {
	if v := strs(attrs, name); len(v) > 0 {
		return v[0]
	}
	return ""
}

func integer(attrs goipp.Attributes, name string) (int, bool) {
	for _, a := range attrs {
		if a.Name == name && len(a.Values) > 0 {
			v, ok := a.Values[0].V.(goipp.Integer)
			return int(v), ok
		}
	}
	return 0, false
}

func boolean(attrs goipp.Attributes, name string) bool {
	for _, a := range attrs {
		if a.Name == name && len(a.Values) > 0 {
			v, ok := a.Values[0].V.(goipp.Boolean)
			return ok && bool(v)
		}
	}
	return false
}

// filtered returns a function that adds only the attributes the client asked
// for. Group names such as "all" or "job-template" select everything.
func filtered(op goipp.Attributes, out *goipp.Attributes, fallback []string) func(goipp.Attribute) {
	want := strs(op, "requested-attributes")
	if len(want) == 0 {
		want = fallback
	}
	everything := len(want) == 0
	for _, g := range []string{"all", "printer-description", "job-description", "job-template"} {
		everything = everything || slices.Contains(want, g)
	}
	return func(a goipp.Attribute) {
		if everything || slices.Contains(want, a.Name) {
			out.Add(a)
		}
	}
}

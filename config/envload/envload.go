// Package envload reads explicitly tagged application settings. It does not
// modify the framework's own configuration precedence or the process environment.
package envload

import (
	"errors"
	"math"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/yshengliao/gortexa/config"
)

type Tier string

const (
	Canonical Tier = "canonical"
	Alias     Tier = "alias"
	Default   Tier = "default"
)

// Source contains names only. Field is the dotted Go field path.
type Source struct {
	Field, Key string
	Tier       Tier
}
type Report struct{ Sources []Source }

// Overrides returns the actual environment names, once per key, in sorted order.
func (r Report) Overrides() []string {
	var keys []string
	for _, s := range r.Sources {
		if s.Tier != Default {
			keys = append(keys, s.Key)
		}
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

type MissingError struct{ Key string }

func (e *MissingError) Error() string { return "missing required environment key " + e.Key }

type ParseError struct{ Key string }

func (e *ParseError) Error() string { return "cannot parse environment key " + e.Key }

type GroupError struct{ Keys []string }

func (e *GroupError) Error() string { return "inconsistent sources for " + strings.Join(e.Keys, ", ") }

type options struct {
	prefix, separator string
	lookup            func(string) (string, bool)
	aliases           []alias
	groups            [][]string
	emptyAsUnset      []string
}
type alias struct {
	name  string
	keys  []string
	split func(string) ([]string, error)
}
type Option func(*options)

// WithPrefix prepends the exact prefix including any delimiter. Default is empty.
func WithPrefix(s string) Option                       { return func(o *options) { o.prefix = s } }
func WithSeparator(s string) Option                    { return func(o *options) { o.separator = s } }
func WithLookup(fn func(string) (string, bool)) Option { return func(o *options) { o.lookup = fn } }

// WithEmptyAsUnset treats an exact empty string as absent for the named,
// fully prefixed canonical keys. Aliases and defaults then apply as usual.
// Unknown keys and config.Secret fields are rejected. Whitespace is preserved.
func WithEmptyAsUnset(keys ...string) Option {
	keys = slices.Clone(keys)
	return func(o *options) { o.emptyAsUnset = append(o.emptyAsUnset, keys...) }
}

// WithAlias names the fully prefixed destination and an exact legacy key.
// Multiple aliases are tried in declaration order.
func WithAlias(key, legacy string) Option {
	return WithSplitAlias(legacy, []string{key}, func(v string) ([]string, error) { return []string{v}, nil })
}

// WithSplitAlias treats all destinations as an atomic group. The callback
// returns one value per destination in order. Its errors are never exposed.
func WithSplitAlias(name string, keys []string, split func(string) ([]string, error)) Option {
	keys = slices.Clone(keys)
	return func(o *options) {
		o.aliases = append(o.aliases, alias{name, keys, split})
		if len(keys) > 1 {
			o.groups = append(o.groups, keys)
		}
	}
}

// WithGroup requires all members to come from the same tier. Aliased
// members must all come from the same combined alias.
func WithGroup(keys ...string) Option {
	keys = slices.Clone(keys)
	return func(o *options) { o.groups = append(o.groups, keys) }
}

type field struct {
	dst                  reflect.Value
	source               Source
	name, raw, fallback  string
	required, hasDefault bool
}

var errSchema = errors.New("envload: invalid destination, tag or option")

// Load resolves canonical names, aliases and defaults, in that order.
// Use env tags on scalar fields and nested struct prefixes, required:"true"
// and default tags as needed. Credential fields must use config.Secret.
// Untagged scalar fields and absent optional fields retain their values.
// Nothing is written on failure.
func Load(dst any, opts ...Option) (Report, error) {
	v := reflect.ValueOf(dst)
	if v.Kind() != reflect.Pointer || v.IsNil() || v.Elem().Kind() != reflect.Struct {
		return Report{}, errSchema
	}
	o := options{lookup: os.LookupEnv, separator: "__"}
	for _, opt := range opts {
		if opt == nil {
			return Report{}, errSchema
		}
		opt(&o)
	}
	if o.lookup == nil {
		return Report{}, errSchema
	}
	var fields []*field
	if err := collect(v.Elem(), "", o.prefix, o.separator, &fields); err != nil {
		return Report{}, err
	}
	byName := make(map[string]*field, len(fields))
	for _, f := range fields {
		if byName[f.name] != nil || !validName(f.name) {
			return Report{}, errSchema
		}
		byName[f.name] = f
		if raw, ok := o.lookup(f.name); ok {
			f.raw = raw
			f.source.Tier = Canonical
		}
	}
	for _, key := range o.emptyAsUnset {
		f := byName[key]
		if f == nil || f.dst.Type() == reflect.TypeFor[config.Secret]() {
			return Report{}, errSchema
		}
		if f.raw == "" {
			f.source.Tier = ""
		}
	}
	for _, keys := range o.groups {
		if len(keys) < 2 || !validKeys(keys, byName) {
			return Report{}, errSchema
		}
		// Reject partial canonical groups before looking at lower tiers.
		canonical := byName[keys[0]].source.Tier == Canonical
		for _, k := range keys[1:] {
			if (byName[k].source.Tier == Canonical) != canonical {
				return Report{}, &GroupError{slices.Clone(keys)}
			}
		}
	}
	seen := map[string]bool{}
	for _, a := range o.aliases {
		if a.split == nil || !validName(a.name) || byName[a.name] != nil || seen[a.name] || !validKeys(a.keys, byName) {
			return Report{}, errSchema
		}
		seen[a.name] = true
		if slices.ContainsFunc(a.keys, func(k string) bool { return byName[k].source.Tier != "" }) {
			continue
		}
		raw, ok := o.lookup(a.name)
		if !ok {
			continue
		}
		parts, err := a.split(raw)
		if err != nil || len(parts) != len(a.keys) {
			return Report{}, &ParseError{a.name}
		}
		for i, key := range a.keys {
			f := byName[key]
			f.raw, f.source.Key, f.source.Tier = parts[i], a.name, Alias
		}
	}
	for _, f := range fields {
		if f.source.Tier == "" && f.hasDefault {
			f.raw, f.source.Tier = f.fallback, Default
		}
	}
	for _, keys := range o.groups {
		first := byName[keys[0]].source
		for _, key := range keys[1:] {
			s := byName[key].source
			if s.Tier != first.Tier || s.Tier == Alias && s.Key != first.Key {
				return Report{}, &GroupError{slices.Clone(keys)}
			}
		}
	}
	// Stage only explicitly set scalar fields. Do not copy unrelated state
	// such as application-owned mutexes or mutate nested pointers.
	var report Report
	staged := make([]reflect.Value, len(fields))
	for i, f := range fields {
		if f.required && f.raw == "" {
			return Report{}, &MissingError{f.source.Key}
		}
		if f.source.Tier == "" {
			continue
		}
		tmp := reflect.New(f.dst.Type()).Elem()
		if !parse(tmp, f.raw) {
			return Report{}, &ParseError{f.source.Key}
		}
		staged[i] = tmp
		report.Sources = append(report.Sources, f.source)
	}
	for i, x := range staged {
		if x.IsValid() {
			fields[i].dst.Set(x)
		}
	}
	return report, nil
}

func validName(s string) bool { return s != "" && !strings.ContainsAny(s, "=\x00\r\n") }
func validKeys(keys []string, fields map[string]*field) bool {
	if len(keys) == 0 {
		return false
	}
	for i, k := range keys {
		if fields[k] == nil || slices.Contains(keys[:i], k) {
			return false
		}
	}
	return true
}

func collect(v reflect.Value, path, prefix, sep string, out *[]*field) error {
	for i := range v.NumField() {
		sf := v.Type().Field(i)
		name, tagged := sf.Tag.Lookup("env")
		if name == "-" {
			continue
		}
		if !sf.IsExported() {
			if tagged {
				return errSchema
			}
			continue
		}
		fv := v.Field(i)
		key := prefix + name
		full := path + sf.Name
		if fv.Kind() == reflect.Struct {
			if sf.Tag.Get("required") != "" || sf.Tag.Get("credential") != "" {
				return errSchema
			}
			if _, has := sf.Tag.Lookup("default"); has {
				return errSchema
			}
			if name != "" {
				key += sep
			}
			if err := collect(fv, full+".", key, sep, out); err != nil {
				return err
			}
			continue
		}
		if !tagged {
			continue
		}
		if name == "" {
			return errSchema
		}
		switch fv.Kind() {
		case reflect.String, reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
		default:
			return errSchema
		}
		credential := sf.Tag.Get("credential")
		req := sf.Tag.Get("required")
		if (req != "" && req != "true" && req != "false") || (credential != "" && credential != "true" && credential != "false") || credential == "true" && sf.Type != reflect.TypeFor[config.Secret]() {
			return errSchema
		}
		val, has := sf.Tag.Lookup("default")
		if sf.Type == reflect.TypeFor[config.Secret]() && has {
			return errSchema
		}
		*out = append(*out, &field{dst: fv, source: Source{Field: full, Key: key}, name: key, required: req == "true", fallback: val, hasDefault: has})
	}
	return nil
}

func parse(v reflect.Value, s string) bool {
	if v.Type() == reflect.TypeFor[time.Duration]() {
		d, err := time.ParseDuration(s)
		v.SetInt(int64(d))
		return err == nil
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString(s)
		return true
	case reflect.Bool:
		b, err := strconv.ParseBool(s)
		v.SetBool(b)
		return err == nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		x, err := strconv.ParseInt(s, 10, v.Type().Bits())
		v.SetInt(x)
		return err == nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		x, err := strconv.ParseUint(s, 10, v.Type().Bits())
		v.SetUint(x)
		return err == nil
	case reflect.Float32, reflect.Float64:
		x, err := strconv.ParseFloat(s, v.Type().Bits())
		v.SetFloat(x)
		return err == nil && !math.IsNaN(x) && !math.IsInf(x, 0)
	}
	return false
}

package config

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

type hashOptions struct {
	excluded map[string]bool
	key      []byte
}
type HashOption func(*hashOptions) error

var errHash = errors.New("config: invalid effective hash input or option")

// ExcludePaths omits named fields. Paths use exported Go field names
// separated by dots and decimal indices for arrays, not YAML tag names.
// In map keys, escape dots and backslashes with a backslash. Use \0
// for an empty key. Unknown paths fail instead of silently retaining a sensitive field.
func ExcludePaths(paths ...string) HashOption {
	paths = slices.Clone(paths)
	return func(o *hashOptions) error {
		for _, p := range paths {
			if p == "" {
				return errHash
			}
			o.excluded[p] = false
		}
		return nil
	}
}

// DigestCredentials includes keyed digests of string credentials. Use the
// same independent, randomly generated comparison key across instances.
func DigestCredentials(key []byte) HashOption {
	key = bytes.Clone(key)
	return func(o *hashOptions) error {
		if len(key) < 32 || o.key != nil {
			return errHash
		}
		o.key = key
		return nil
	}
}

type Fingerprint struct {
	Hash      string   `json:"hash"`
	Label     string   `json:"label,omitempty"`
	Overrides []string `json:"overrides,omitempty"`
}

// FingerprintOf attaches a public label and override names without changing
// the effective hash. Never pass values or credentials in the metadata.
func FingerprintOf(v any, label string, overrides []string, opts ...HashOption) (Fingerprint, error) {
	hash, err := EffectiveHash(v, opts...)
	if err != nil {
		return Fingerprint{}, err
	}
	names := slices.Clone(overrides)
	slices.Sort(names)
	return Fingerprint{Hash: hash, Label: label, Overrides: slices.Compact(names)}, nil
}

// EffectiveHash compares final values after all overrides. It encodes only
// exported fields, string-keyed maps, lists, time.Time and primitive values.
// Secret and credential:"true" strings are masked by default.
func EffectiveHash(v any, opts ...HashOption) (string, error) {
	o := hashOptions{excluded: make(map[string]bool)}
	for _, opt := range opts {
		if opt == nil || opt(&o) != nil {
			return "", errHash
		}
	}
	canonical, err := o.value(reflect.ValueOf(v), "", false, 0)
	if err != nil {
		return "", err
	}
	for _, found := range o.excluded {
		if !found {
			return "", errHash
		}
	}
	// encoding/json sorts string map keys and formats each finite number
	// independently of the source notation and the process locale.
	data, err := json.Marshal(canonical)
	if err != nil {
		return "", errHash
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func mapPath(k string) string {
	if k == "" {
		return `\0`
	}
	return strings.ReplaceAll(strings.ReplaceAll(k, `\`, `\\`), ".", `\.`)
}

func joinPath(prefix, field string) string {
	if prefix == "" {
		return field
	}
	return prefix + "." + field
}

func (o *hashOptions) value(v reflect.Value, path string, credential bool, depth int) (any, error) {
	if depth > 64 {
		return nil, errHash
	}
	if _, ok := o.excluded[path]; ok {
		o.excluded[path] = true
		return nil, nil
	}
	if !v.IsValid() {
		return nil, nil
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return nil, nil
		}
		return o.value(v.Elem(), path, credential, depth+1)
	}
	if credential || v.Type() == reflect.TypeFor[Secret]() {
		if v.Kind() != reflect.String {
			return nil, errHash
		}
		if o.key == nil {
			return nil, nil
		}
		mac := hmac.New(sha256.New, o.key)
		mac.Write([]byte(path))
		mac.Write([]byte{0})
		mac.Write([]byte(v.String()))
		return hex.EncodeToString(mac.Sum(nil)), nil
	}
	if v.Type() == reflect.TypeFor[time.Time]() {
		return v.Interface().(time.Time).UTC(), nil
	}
	switch v.Kind() {
	case reflect.Struct:
		obj := make(map[string]any, v.NumField())
		for i := range v.NumField() {
			sf := v.Type().Field(i)
			if !sf.IsExported() {
				continue
			}
			tag := sf.Tag.Get("credential")
			if tag != "" && tag != "true" && tag != "false" {
				return nil, errHash
			}
			item, err := o.value(v.Field(i), joinPath(path, sf.Name), tag == "true", depth+1)
			if err != nil {
				return nil, err
			}
			obj[sf.Name] = item
		}
		return obj, nil
	case reflect.Map:
		if v.Type().Key().Kind() != reflect.String || v.Type().Key() == reflect.TypeFor[Secret]() {
			return nil, errHash
		}
		if v.IsNil() {
			return nil, nil
		}
		obj := make(map[string]any, v.Len())
		it := v.MapRange()
		for it.Next() {
			k := it.Key().String()
			if !utf8.ValidString(k) || strings.IndexByte(k, 0) >= 0 {
				return nil, errHash
			}
			item, err := o.value(it.Value(), joinPath(path, mapPath(k)), false, depth+1)
			if err != nil {
				return nil, err
			}
			obj[k] = item
		}
		return obj, nil
	case reflect.Array, reflect.Slice:
		if v.Kind() == reflect.Slice && v.IsNil() {
			return nil, nil
		}
		list := make([]any, v.Len())
		for i := range v.Len() {
			item, err := o.value(v.Index(i), joinPath(path, strconv.Itoa(i)), false, depth+1)
			if err != nil {
				return nil, err
			}
			list[i] = item
		}
		return list, nil
	case reflect.String:
		if !utf8.ValidString(v.String()) {
			return nil, errHash
		}
		return v.String(), nil
	case reflect.Bool:
		return v.Bool(), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v.Uint(), nil
	case reflect.Float32, reflect.Float64:
		if v.Float() == 0 {
			return 0, nil
		}
		return v.Convert(reflect.TypeFor[float64]()).Float(), nil
	}
	return nil, errHash
}

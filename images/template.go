package images

import (
	"fmt"
	"html/template"
	"net/url"
	"slices"
	"strings"
)

// VariantURL builds the public URL for a variant key under baseURL, escaping
// each path segment cleanly.
func VariantURL(baseURL, sourceKey string, v Variant) string {
	return keyURL(baseURL, VariantKey(sourceKey, v))
}

func keyURL(baseURL, key string) string {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	parts := strings.Split(strings.TrimPrefix(key, "/"), "/")
	escaped := make([]string, len(parts))
	for i, part := range parts {
		escaped[i] = url.PathEscape(part)
	}
	if base == "" {
		return "/" + strings.Join(escaped, "/")
	}
	return base + "/" + strings.Join(escaped, "/")
}

// Srcset builds an HTML srcset string from the actual generated widths recorded
// in r.Variants (sorted by ascending width), optionally filtered by Format.
// Unlike the stateless Srcset(baseURL, sourceKey, variants...) helper, this
// emits exact widths even when a FitContain variant came out narrower than its
// configured target width.
func (r Result) Srcset(baseURL string, formatFilter ...Format) string {
	var matched []StoredVariant
	for _, sv := range r.Variants {
		if sv.Width <= 0 {
			continue
		}
		if len(formatFilter) > 0 && formatFilter[0] != "" && sv.Format != formatFilter[0] {
			continue
		}
		matched = append(matched, sv)
	}
	slices.SortStableFunc(matched, func(a, b StoredVariant) int {
		return a.Width - b.Width
	})
	entries := make([]string, len(matched))
	for i, sv := range matched {
		entries[i] = fmt.Sprintf("%s %dw", keyURL(baseURL, sv.Key), sv.Width)
	}
	return strings.Join(entries, ", ")
}

// Srcset builds a standard HTML srcset attribute value (sorted by ascending
// width) from variants with Width > 0, for example:
//
//	https://cdn.example/products/shoe_sm.webp 400w, https://cdn.example/products/shoe_lg.webp 1200w
func Srcset(baseURL, sourceKey string, variants ...Variant) string {
	sized := make([]Variant, 0, len(variants))
	for _, v := range variants {
		if v.Width > 0 {
			sized = append(sized, v)
		}
	}
	slices.SortStableFunc(sized, func(a, b Variant) int {
		return a.Width - b.Width
	})
	entries := make([]string, len(sized))
	for i, v := range sized {
		entries[i] = fmt.Sprintf("%s %dw", VariantURL(baseURL, sourceKey, v), v.Width)
	}
	return strings.Join(entries, ", ")
}

// TemplateFuncs returns template helpers ready to merge into
// app.HTTP.Render.Funcs:
//
//   - imgURL(sourceKey, variantName): returns the URL for the named variant.
//   - imgSrcset(sourceKey, format...): returns an HTML srcset string for all
//     width-bearing variants, optionally filtered by format ("webp", "jpeg", "png").
func TemplateFuncs(baseURL string, variants ...Variant) template.FuncMap {
	byName := make(map[string]Variant, len(variants))
	copied := slices.Clone(variants)
	for _, v := range copied {
		byName[v.Name] = v
	}
	return template.FuncMap{
		"imgURL": func(sourceKey, variantName string) string {
			v, ok := byName[variantName]
			if !ok {
				return ""
			}
			return VariantURL(baseURL, sourceKey, v)
		},
		"imgSrcset": func(sourceKey string, formatFilter ...string) string {
			if len(formatFilter) == 0 || formatFilter[0] == "" {
				return Srcset(baseURL, sourceKey, copied...)
			}
			want := Format(strings.ToLower(formatFilter[0]))
			var matched []Variant
			for _, v := range copied {
				if v.Format == want {
					matched = append(matched, v)
				}
			}
			return Srcset(baseURL, sourceKey, matched...)
		},
	}
}

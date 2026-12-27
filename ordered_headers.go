package requests

import (
	"context"
	"net/http"
	"slices"
	"strings"
)

// HeaderField is one header name and its values in occurrence order.
// Names beginning with a colon carry transport metadata only.
type HeaderField struct {
	Key    string
	Values []string
}

// HeaderOrder lists headers in the caller's preferred order. Names are
// case-insensitive. Repeated fields append values at the first position.
type HeaderOrder []HeaderField

// Keys returns the header names in order.
func (h HeaderOrder) Keys() []string {
	keys := make([]string, len(h))
	for i, field := range h {
		keys[i] = field.Key
	}
	return keys
}

func (h HeaderOrder) index(key string) int {
	return slices.IndexFunc(h, func(field HeaderField) bool { return strings.EqualFold(field.Key, key) })
}

// Get returns the values of the first matching field and whether it exists.
func (h HeaderOrder) Get(key string) ([]string, bool) {
	if i := h.index(key); i >= 0 {
		return h[i].Values, true
	}
	return nil, false
}

func cloneOrderedHeaders(headers HeaderOrder) HeaderOrder {
	if headers == nil {
		return nil
	}
	clone := make(HeaderOrder, 0, len(headers))
	for _, field := range headers {
		if i := clone.index(field.Key); i >= 0 {
			clone[i].Values = append(clone[i].Values, field.Values...)
		} else {
			clone = append(clone, HeaderField{field.Key, slices.Clone(field.Values)})
		}
	}
	return clone
}

func isPseudoHeader(name string) bool {
	return strings.HasPrefix(name, ":")
}

func (m *requestMetadata) setOrderedHeaders(headers HeaderOrder) {
	m.headers = nil
	for _, field := range headers {
		if !isPseudoHeader(field.Key) {
			for _, value := range field.Values {
				m.addHeader(field.Key, privateValue(value))
			}
		}
	}
}

func addHeaderValues(dst http.Header, src http.Header, ordered HeaderOrder) {
	for _, field := range ordered {
		if !isPseudoHeader(field.Key) {
			for _, value := range field.Values {
				dst.Add(field.Key, value)
			}
		}
	}
	for key, values := range src {
		if ordered.index(key) >= 0 {
			continue
		}
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func overlayHeaderValues(dst http.Header, src http.Header, ordered HeaderOrder) {
	for key := range src {
		deleteHeaderValues(dst, key)
	}
	for _, field := range ordered {
		deleteHeaderValues(dst, field.Key)
	}
	addHeaderValues(dst, src, ordered)
}

func deleteHeaderValues(headers http.Header, key string) {
	headers.Del(key)
	for existing := range headers {
		if strings.EqualFold(existing, key) {
			delete(headers, existing)
		}
	}
}

func (h *HeaderOrder) set(key string, values []string) {
	if i := h.index(key); i >= 0 {
		(*h)[i].Values = slices.Clone(values)
		return
	}
	*h = append(*h, HeaderField{key, slices.Clone(values)})
}

func (h *HeaderOrder) add(key, value string) {
	if i := h.index(key); i >= 0 {
		(*h)[i].Values = append((*h)[i].Values, value)
		return
	}
	*h = append(*h, HeaderField{key, []string{value}})
}

func (h *HeaderOrder) remove(key string) {
	if i := h.index(key); i >= 0 {
		*h = slices.Delete(*h, i, i+1)
	}
}

func mergeOrderedHeaders(base, override HeaderOrder) HeaderOrder {
	if base == nil {
		return cloneOrderedHeaders(override)
	}
	merged := cloneOrderedHeaders(base)
	for _, field := range override {
		merged.remove(field.Key)
		merged = append(merged, HeaderField{field.Key, slices.Clone(field.Values)})
	}
	return merged
}

func (h *HeaderOrder) syncValues(semantic http.Header) {
	fields := *h
	out := fields[:0]
	for _, field := range fields {
		if !isPseudoHeader(field.Key) {
			values := semantic.Values(field.Key)
			if len(values) == 0 {
				continue
			}
			field.Values = slices.Clone(values)
		}
		out = append(out, field)
	}
	clear(fields[len(out):])
	*h = out
}

type orderedHeadersContextKey struct{}

func withOrderedHeaders(req *http.Request, headers HeaderOrder) *http.Request {
	if len(headers) == 0 {
		return req
	}
	ctx := context.WithValue(req.Context(), orderedHeadersContextKey{}, cloneOrderedHeaders(headers))
	return req.WithContext(ctx)
}

// OrderedHeaders returns a detached copy of req's header order. Ordinary
// entries reflect the current request, including any redirect or jar changes.
// Only transports that read this metadata can honor the requested wire order.
func OrderedHeaders(req *http.Request) (HeaderOrder, bool) {
	if req == nil {
		return nil, false
	}
	headers, _ := req.Context().Value(orderedHeadersContextKey{}).(HeaderOrder)
	// Redirects inherit the initial context even when net/http removes headers.
	current := cloneOrderedHeaders(headers)
	current.syncValues(req.Header)
	if len(current) == 0 {
		return nil, false
	}
	return current, true
}

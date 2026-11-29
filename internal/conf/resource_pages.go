package conf

import (
	"fmt"
	"strings"
)

// ResourcePages maps an RFC 8707 resource URI to the approval page that resource is sent to.
// It is read from comma separated resource=url pairs. A resource URI has no query component, so
// the first "=" in a pair always separates the two.
type ResourcePages map[string]string

// Decode implements envconfig's Decoder.
func (p *ResourcePages) Decode(value string) error {
	pages := ResourcePages{}
	for _, pair := range strings.Split(value, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		resource, page, ok := strings.Cut(pair, "=")
		resource, page = strings.TrimSpace(resource), strings.TrimSpace(page)
		if !ok || resource == "" || page == "" {
			return fmt.Errorf("authorization page %q must be written resource=url", pair)
		}
		pages[resource] = page
	}
	*p = pages
	return nil
}

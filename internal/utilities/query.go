package utilities

import (
	"net/http"
	"strconv"
)

// PositiveQueryInt is a query parameter above zero, or fallback where it is missing or anything else.
func PositiveQueryInt(r *http.Request, name string, fallback int) int {
	v, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

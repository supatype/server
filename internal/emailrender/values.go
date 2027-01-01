package emailrender

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// largestExact is the largest whole number a browser holds exactly. A number written with a point or
// an exponent that is a whole number past it is refused, as the TypeScript renderer refuses it.
const largestExact = 1<<53 - 1

var (
	wholeLiteral = regexp.MustCompile(`^-?[0-9]+$`)
	mergeTag     = regexp.MustCompile(`\{\{[^{}]*\}\}`)
	webScheme    = regexp.MustCompile(`^[Hh][Tt][Tt][Pp][Ss]?://`)
	mailScheme   = regexp.MustCompile(`^[Mm][Aa][Ii][Ll][Tt][Oo]:`)
	linkRefused  = regexp.MustCompile("[\\x00-\\x20\\x7F-\\x{a0}\"<>\\\\`]")
	pictureWeb   = regexp.MustCompile(`^[Hh][Tt][Tt][Pp][Ss]?://[^\x00-\x20"<>\\]+$`)
	lineBreaks   = strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u2028", "\n", "\u2029", "\n")
	oneLineRuns  = regexp.MustCompile(`[\t\n]+`)
	entities     = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
)

func escapeHTML(value string) string { return entities.Replace(value) }

// cleanText gives well formed text with one kind of line break and no other control characters.
func cleanText(value string) string {
	value = lineBreaks.Replace(strings.ToValidUTF8(value, "\uFFFD"))
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\t' && r != '\n' {
			return -1
		}
		return r
	}, value)
}

func oneLine(value string) string { return oneLineRuns.ReplaceAllString(value, " ") }

// trimEdges removes the spaces and line breaks at each end.
func trimEdges(value string) string { return strings.Trim(value, " \t\n\u00a0") }

func tagName(tag string) string { return trimEdges(tag[2 : len(tag)-2]) }

// floatText prints a number as ECMAScript does.
func floatText(value float64) (string, bool) {
	size := math.Abs(value)
	if math.IsNaN(value) || math.IsInf(value, 0) || (value == math.Trunc(value) && size > largestExact) {
		return "", false
	}
	if value == 0 {
		return "0", true
	}
	if size >= 1e-6 {
		return strconv.FormatFloat(value, 'f', -1, 64), true
	}
	mantissa, exponent, _ := strings.Cut(strconv.FormatFloat(value, 'e', -1, 64), "e-")
	return mantissa + "e-" + strings.TrimLeft(exponent, "0"), true
}

// numberText keeps a whole number digit for digit, so a large id is never rounded.
func numberText(value json.Number) (string, bool) {
	literal := value.String()
	if wholeLiteral.MatchString(literal) {
		if literal == "-0" {
			return "0", true
		}
		return literal, true
	}
	number, err := strconv.ParseFloat(literal, 64)
	if err != nil {
		return "", false
	}
	return floatText(number)
}

// exact says whether a browser reads the number without rounding it past use.
func exact(value json.Number) bool {
	number, err := strconv.ParseFloat(value.String(), 64)
	_, ok := floatText(number)
	return err == nil && ok
}

// valueText is the text of a string, number, boolean, null or missing value. Anything else is
// refused.
func valueText(value any, name string, maxBytes int) (string, error) {
	text, ok := "", true
	switch typed := value.(type) {
	case nil:
	case bool:
		text = strconv.FormatBool(typed)
	case json.Number:
		text, ok = numberText(typed)
	case float64:
		text, ok = floatText(typed)
	case string:
		if len(typed) > maxBytes {
			return "", &Error{KindTooLarge, name}
		}
		text = cleanText(typed)
	default:
		ok = false
	}
	if !ok {
		return "", &Error{KindBadValue, name}
	}
	return text, nil
}

// linkAddress says whether a link may be used, and gives it without the space around it. It must be
// a web or mail address before anything is filled in, and the fixed part must name the destination:
// a merge tag may only follow the host and a `/`, `?` or `#`, or for mail the `?` after the address.
func linkAddress(value string) (string, bool) {
	link := trimEdges(value)
	if linkRefused.MatchString(link) {
		return "", false
	}
	if scheme := webScheme.FindString(link); scheme != "" {
		host := link[len(scheme):]
		if end := strings.IndexAny(host, "/?#"); end >= 0 {
			host = host[:end]
		}
		return link, host != "" && !strings.ContainsAny(host, "{}")
	}
	scheme := mailScheme.FindString(link)
	if scheme == "" {
		return "", false
	}
	// An address is required: `mailto:?to={{email}}` would let a record name who is written to.
	address, _, _ := strings.Cut(link[len(scheme):], "?")
	return link, address != "" && !strings.ContainsAny(address, "{}")
}

// encodePart percent encodes a value that goes inside an address, as `encodeURIComponent` does.
func encodePart(value string) string {
	const hex = "0123456789ABCDEF"
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.IndexByte("-_.!~*'()", b) >= 0 {
			out.WriteByte(b)
		} else {
			out.Write([]byte{'%', hex[b>>4], hex[b&15]})
		}
	}
	return out.String()
}

package emailrender

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
)

// The same two hashes are in the TypeScript test beside `@supatype/shared/email`. A change to either
// file has to be copied to the other repository and recorded on both sides.
const (
	blocksHash   = "99a18a17f6182e443e751efb443962c10746cad42e436e9aa640122042f5cd43"
	fixturesHash = "b8a6d5c92b5f6abc2ff0cc6c5294d36ab4cfe9bf43bde4b56e2eac030a3644ad"
)

type fixtureCase struct {
	Name   string          `json:"name"`
	Design json.RawMessage `json:"design"`
	Tags   []string        `json:"tags"`
	Values map[string]any  `json:"values"`
	Custom []Block         `json:"custom"`
	Expect struct {
		Subject string `json:"subject"`
		HTML    string `json:"html"`
		Text    string `json:"text"`
		Error   Kind   `json:"error"`
		Detail  string `json:"detail"`
	} `json:"expect"`
}

type fixtureFile struct {
	Pictures map[string]string `json:"pictures"`
	Cases    []fixtureCase     `json:"cases"`
}

func decodeNumbers(t *testing.T, data []byte, into any) {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(into); err != nil {
		t.Fatal(err)
	}
}

// expand turns the fixtures' `$repeat` and `$bigint` into the values they stand for.
func expand(value any) any {
	switch typed := value.(type) {
	case []any:
		for i := range typed {
			typed[i] = expand(typed[i])
		}
	case map[string]any:
		if big, ok := typed["$bigint"].(string); ok {
			return json.Number(big)
		}
		if repeat, ok := typed["$repeat"].([]any); ok {
			times, _ := strconv.Atoi(repeat[1].(json.Number).String())
			return strings.Repeat(repeat[0].(string), times)
		}
		for key := range typed {
			typed[key] = expand(typed[key])
		}
	}
	return value
}

// design is the case's design as it is stored. It is handed over byte for byte unless a marker has
// to be expanded, so that the renderer does its own decoding.
func design(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	if !bytes.Contains(raw, []byte(`"$`)) {
		return raw
	}
	var value any
	decodeNumbers(t, raw, &value)
	expanded, err := json.Marshal(expand(value))
	if err != nil {
		t.Fatal(err)
	}
	return expanded
}

func readFixtures(t *testing.T) fixtureFile {
	t.Helper()
	data, err := os.ReadFile("testdata/fixtures.json")
	if err != nil {
		t.Fatal(err)
	}
	var file fixtureFile
	decodeNumbers(t, data, &file)
	return file
}

func checkCase(t *testing.T, c fixtureCase, pictures map[string]string) {
	t.Helper()
	expand(map[string]any(c.Values))
	email, err := Render(design(t, c.Design), Options{
		Tags:   c.Tags,
		Values: c.Values,
		Blocks: c.Custom,
		PictureURL: func(bucket, path string) (string, bool) {
			url, ok := pictures[bucket+"/"+path]
			return url, ok
		},
	})
	var refusal *Error
	switch {
	case errors.As(err, &refusal):
		if refusal.Kind != c.Expect.Error || !strings.HasPrefix(refusal.Detail, c.Expect.Detail) {
			t.Errorf("refused with %s %.200q, want %s %q", refusal.Kind, refusal.Detail, c.Expect.Error, c.Expect.Detail)
		}
	case err != nil:
		t.Fatal(err)
	case c.Expect.Error != "":
		t.Errorf("drew an email, want %s", c.Expect.Error)
	default:
		same(t, "subject", email.Subject, c.Expect.Subject)
		same(t, "html", email.HTML, c.Expect.HTML)
		same(t, "text", email.Text, c.Expect.Text)
	}
}

// same reports where two strings first differ.
func same(t *testing.T, what, got, want string) {
	t.Helper()
	if got == want {
		return
	}
	at := 0
	for at < len(got) && at < len(want) && got[at] == want[at] {
		at++
	}
	from := max(0, at-60)
	t.Errorf("%s differs at byte %d:\n got %q\nwant %q", what, at, got[from:min(len(got), at+60)], want[from:min(len(want), at+60)])
}

func TestSharedSamples(t *testing.T) {
	file := readFixtures(t)
	if len(file.Cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range file.Cases {
		t.Run(c.Name, func(t *testing.T) { checkCase(t, c, file.Pictures) })
	}
}

func TestSharedFilesAreTheRecordedOnes(t *testing.T) {
	for path, want := range map[string]string{"blocks.json": blocksHash, "testdata/fixtures.json": fixturesHash} {
		data, err := os.ReadFile(path) // #nosec G304 -- the two file names above
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")))
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s has hash %s, want %s", path, got, want)
		}
	}
}

func TestCheckRefusesWhatCouldNotBeSent(t *testing.T) {
	design := func(settings, blocks string) []byte {
		return []byte(`{"subject":"Hi {{name}}","settings":` + settings + `,"blocks":[` + blocks + `]}`)
	}
	const fine = `{"type":"button","data":{"label":"Open {{name}}","link":"https://shop.test/o/{{id}}"}}`
	for _, c := range []struct {
		name             string
		settings, blocks string
		kind             Kind
		detail           string
	}{
		{"a good design", `{"font":"georgia"}`, fine, "", ""},
		{"no font", `{}`, fine, "", ""},
		{"an unknown font", `{"font":"helvetica"}`, fine, KindBadDesign, "font"},
		{"an unknown block", `{}`, `{"type":"video","data":{}}`, KindUnknownBlock, "video"},
		{"a merge tag the email may not use", `{}`, `{"type":"text","data":{"text":"{{secret}}"}}`, KindUnknownMergeTag, "secret"},
		{"a button with no link", `{}`, `{"type":"button","data":{"label":"Open"}}`, KindBadLink, ""},
	} {
		err := Check(design(c.settings, c.blocks), []string{"id", "name"})
		var refused *Error
		switch {
		case c.kind == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.kind != "" && (!errors.As(err, &refused) || refused.Kind != c.kind || refused.Detail != c.detail):
			t.Errorf("%s: %v, want %s: %s", c.name, err, c.kind, c.detail)
		}
	}
}

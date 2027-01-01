package emailrender

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed blocks.json
var blocksFile []byte

// Field is one setting of a block, in the shape Studio's field configuration takes.
type Field struct {
	Name      string              `json:"name"`
	Label     string              `json:"label"`
	Widget    string              `json:"widget"`
	Required  bool                `json:"required"`
	Localized bool                `json:"localized"`
	Options   map[string][]string `json:"options,omitempty"`
}

// Block is one block: its name and fields, and its templates for HTML and plain text.
type Block struct {
	Name        string  `json:"name"`
	Label       string  `json:"label"`
	Description string  `json:"description"`
	Icon        string  `json:"icon"`
	Fields      []Field `json:"fields"`
	Template    string  `json:"template"`
	Text        string  `json:"text"`
}

type limits struct {
	TemplateBytes int `json:"templateBytes"`
	Depth         int `json:"depth"`
	Blocks        int `json:"blocks"`
	OutputBytes   int `json:"outputBytes"`
	SubjectBytes  int `json:"subjectBytes"`
}

type pair struct {
	Before string `json:"before"`
	After  string `json:"after"`
}

type compiledPair struct{ before, after []*node }

type compiledBlock struct {
	label      string
	html, text []*node
}

type library struct {
	limits     limits
	fonts      map[string]string
	frame, row compiledPair
	blocks     []Block
	compiled   map[string]compiledBlock
}

var builtin = mustLoad(blocksFile)

// Blocks are the built in blocks, in the order an editor offers them.
func Blocks() []Block { return append([]Block(nil), builtin.blocks...) }

func mustLoad(data []byte) library {
	lib, err := load(data)
	if err != nil {
		panic(fmt.Sprintf("emailrender: blocks.json: %v", err))
	}
	return lib
}

func load(data []byte) (library, error) {
	var file struct {
		Limits limits            `json:"limits"`
		Fonts  map[string]string `json:"fonts"`
		Frame  pair              `json:"frame"`
		Row    pair              `json:"row"`
		Blocks []Block           `json:"blocks"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return library{}, err
	}
	lib := library{limits: file.Limits, fonts: file.Fonts, blocks: file.Blocks}
	var err error
	if lib.frame, err = compilePair(file.Frame, lib.limits); err != nil {
		return library{}, err
	}
	if lib.row, err = compilePair(file.Row, lib.limits); err != nil {
		return library{}, err
	}
	lib.compiled, err = compileBlocks(file.Blocks, lib.limits)
	return lib, err
}

func compilePair(p pair, l limits) (compiledPair, error) {
	before, err := parseTemplate(p.Before, l)
	if err != nil {
		return compiledPair{}, err
	}
	after, err := parseTemplate(p.After, l)
	return compiledPair{before, after}, err
}

func compileBlocks(blocks []Block, l limits) (map[string]compiledBlock, error) {
	compiled := make(map[string]compiledBlock, len(blocks))
	for _, block := range blocks {
		html, err := parseTemplate(block.Template, l)
		if err != nil {
			return nil, err
		}
		text, err := parseTemplate(block.Text, l)
		if err != nil {
			return nil, err
		}
		compiled[block.Name] = compiledBlock{label: block.Label, html: html, text: text}
	}
	return compiled, nil
}

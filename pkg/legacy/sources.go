package legacy

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// File is a source file sent over an API (the console's upload, an MCP
// or A2A call): its name and its text.
type File struct {
	Name    string `json:"name"`
	Content string `json:"content"`
}

// Limits on sources sent over an API.
const (
	MaxSources     = 200
	MaxSourceBytes = 8 << 20
)

var sourceExt = map[string]bool{".cbl": true, ".cob": true, ".cobol": true, ".cpy": true, ".copy": true, ".cbx": true,
	".sql": true, ".ddl": true, ".rpgle": true, ".sqlrpgle": true, ".rpg": true}

// WriteSources writes sources into a new temporary directory, to analyze
// it: each under its base name (a source names no directory), and only
// COBOL, copybook, SQL and RPG sources. It returns the directory, which
// the caller removes, and the names written, sorted.
func WriteSources(files []File) (string, []string, error) {
	if len(files) == 0 || len(files) > MaxSources {
		return "", nil, errors.New("send the programs' sources: 1 to 200 COBOL (.cbl), copybook (.cpy), SQL DDL (.sql) or RPG (.rpgle) files")
	}
	total := 0
	for _, f := range files {
		total += len(f.Content)
	}
	if total > MaxSourceBytes {
		return "", nil, errors.New("at most 8 MB of sources at a time")
	}
	dir, err := os.MkdirTemp("", "turgon-legacy-")
	if err != nil {
		return "", nil, err
	}
	seen := map[string]bool{}
	var names []string
	for _, f := range files {
		name := filepath.Base(strings.ReplaceAll(f.Name, `\`, "/"))
		var err error
		switch {
		case !sourceExt[strings.ToLower(filepath.Ext(name))] || strings.HasPrefix(name, "."):
			err = errors.New(name + ": not a COBOL, copybook, SQL or RPG source (.cbl, .cpy, .sql, .rpgle...)")
		case seen[strings.ToLower(name)]:
			err = errors.New(name + " is sent twice")
		default:
			seen[strings.ToLower(name)] = true
			names = append(names, name)
			err = os.WriteFile(filepath.Join(dir, name), []byte(f.Content), 0o600)
		}
		if err != nil {
			os.RemoveAll(dir)
			return "", nil, err
		}
	}
	sort.Strings(names)
	return dir, names, nil
}

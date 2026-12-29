package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Respect Droid's precedence: never hide settings-file handlers by placing
// a new standalone hooks file over them.
func droidDestination(generated []byte) (string, []byte, error) {
	for _, path := range []string{hosts["droid"].config, ".factory/hooks/hooks.json"} {
		if _, err := os.Stat(path); err == nil {
			return path, generated, nil
		} else if !os.IsNotExist(err) {
			return "", nil, err
		}
	}
	const path = ".factory/settings.json"
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return "", nil, err
	}
	if err == nil {
		var settings map[string]json.RawMessage
		if err = json.Unmarshal(b, &settings); err != nil {
			return "", nil, fmt.Errorf("%s unchanged: %w", path, err)
		}
		if _, ok := settings["hooks"]; ok {
			wrapped, e := json.Marshal(map[string]json.RawMessage{"hooks": generated})
			return path, wrapped, e
		}
	}
	return hosts["droid"].config, generated, nil
}

type rawObject = map[string]json.RawMessage

func unwrap(doc rawObject, wrapper string) (rawObject, error) {
	if wrapper == "" {
		return doc, nil
	}
	events := rawObject{}
	if b, exists := doc[wrapper]; exists {
		if err := json.Unmarshal(b, &events); err != nil || events == nil {
			return nil, fmt.Errorf("expected an object at %s", wrapper)
		}
	}
	return events, nil
}

// Recognize a previously generated group even when the CLI has moved.
// Other groups, including custom matcher/command combinations, stay intact.
func generatedGroup(old, want json.RawMessage) bool {
	if bytes.Equal(old, want) {
		return true
	}
	var a, b rawObject
	if json.Unmarshal(old, &a) != nil || json.Unmarshal(want, &b) != nil || a == nil || b == nil {
		return false
	}
	if _, ok := b["hooks"]; ok {
		var left, right []json.RawMessage
		if json.Unmarshal(a["hooks"], &left) != nil || json.Unmarshal(b["hooks"], &right) != nil || len(left) != 1 || len(right) != 1 {
			return false
		}
		if !generatedGroup(left[0], right[0]) {
			return false
		}
		delete(a, "hooks")
		delete(b, "hooks")
	} else {
		var oldcmd, newcmd string
		if json.Unmarshal(a["command"], &oldcmd) != nil || json.Unmarshal(b["command"], &newcmd) != nil {
			return false
		}
		if oldcmd != newcmd {
			_, suffix, ok := strings.Cut(newcmd, "' hook")
			if !ok || !strings.HasSuffix(oldcmd, "/coedit' hook"+suffix) {
				return false
			}
		}
		delete(a, "command")
		delete(b, "command")
	}
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

func mergeHooks(file installFile, old []byte) ([]byte, error) {
	var existing, wanted rawObject
	if e := json.Unmarshal(old, &existing); e != nil {
		return nil, e
	}
	if existing == nil {
		return nil, errors.New("expected a JSON settings object")
	}
	if e := json.Unmarshal(file.data, &wanted); e != nil {
		return nil, e
	}
	wrapper := "hooks"
	if file.adapter == "agy" {
		wrapper = "coedit"
	}
	if file.adapter == "droid" && file.path != ".factory/settings.json" {
		wrapper = ""
	}
	dst, e := unwrap(existing, wrapper)
	if e != nil {
		return nil, e
	}
	src, e := unwrap(wanted, wrapper)
	if e != nil {
		return nil, e
	}
	for kind, raw := range src {
		var groups, additions []json.RawMessage
		if b, ok := dst[kind]; ok {
			if json.Unmarshal(b, &groups) != nil || groups == nil {
				return nil, fmt.Errorf("expected an array at %s", kind)
			}
		}
		if e = json.Unmarshal(raw, &additions); e != nil {
			return nil, e
		}
		for _, group := range additions {
			found := false
			for i, other := range groups {
				if generatedGroup(other, group) {
					groups[i] = group
					found = true
					break
				}
			}
			if !found {
				groups = append(groups, group)
			}
		}
		dst[kind], e = json.Marshal(groups)
		if e != nil {
			return nil, e
		}
	}
	if wrapper != "" {
		existing[wrapper], e = json.Marshal(dst)
		if e != nil {
			return nil, e
		}
	}
	out, e := json.MarshalIndent(existing, "", "  ")
	if e != nil {
		return nil, e
	}
	return append(out, '\n'), nil
}

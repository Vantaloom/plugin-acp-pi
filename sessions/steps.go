package sessions

import (
	"encoding/json"
	"fmt"
	"strings"
)

// StepsFrom tells, one line each, what the active branch did from an entry on: what was said, and each tool call with
// its arguments. Results are left out; whoever goes on from this can look again.
func StepsFrom(path, entryID string) ([]string, error) {
	_, entries, err := readFile(path)
	if err != nil {
		return nil, err
	}
	var steps []string
	add := func(who, text string, limit int) {
		if text = strings.TrimSpace(text); text != "" {
			steps = append(steps, who+shorten(text, limit))
		}
	}
	found := false
	for _, e := range activeBranch(entries) {
		if found = found || e.ID == entryID; !found {
			continue
		}
		if e.Type == "custom_message" {
			add("user: ", plainText(contentBlocks(e.Content)), 2000)
			continue
		}
		var m rawMessage
		if e.Type != "message" || json.Unmarshal(e.Message, &m) != nil {
			continue
		}
		blocks := contentBlocks(m.Content)
		switch m.Role {
		case "user":
			add("user: ", plainText(blocks), 2000)
		case "assistant":
			add("assistant: ", plainText(blocks), 2000)
			for _, b := range blocks {
				if b.Type == "toolCall" {
					add("", b.Name+" "+string(b.Arguments), 300)
				}
			}
		case "toolResult":
			if m.IsError {
				add(m.ToolName+" failed: ", plainText(blocks), 300)
			}
		}
	}
	if !found {
		return nil, fmt.Errorf("%s has no entry %s", path, entryID)
	}
	return steps, nil
}

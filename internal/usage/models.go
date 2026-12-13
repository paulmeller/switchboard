package usage

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
)

// Model is one selectable model of an account.
type Model struct {
	ID string `json:"id"`
	// Label is another name the CLI prints for the model.
	Label   string `json:"label,omitempty"`
	Default bool   `json:"default"`
	Hidden  bool   `json:"hidden"`
}

// ModelList is an account's model list. Complete is false when the source may
// know more models than it returned.
type ModelList struct {
	Models   []Model
	Complete bool
	Detail   string
}

var (
	modelID    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:\[\]/-]{0,79}$`)
	modelLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _.()+-]{0,79}$`)
)

// ValidModelID reports whether id is safe to print, store and configure.
func ValidModelID(id string) bool { return modelID.MatchString(id) }

var errModels = safeError("model list unavailable; check the sign-in with the genuine CLI")

// claudeModels is maintained by hand: Claude Code has no command that lists
// models. It is advice only, never a reason to refuse a launch.
var claudeModels = []string{
	"fable", "opus", "sonnet", "haiku",
	"claude-fable-5-2", "claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5",
}

// Models reads an account's models from the tool's own read-only source. env is
// the account's mapped environment.
func Models(ctx context.Context, runner Runner, tool string, env []string) (ModelList, error) {
	switch tool {
	case "claude":
		list := ModelList{Detail: "maintained list in sb"}
		for _, id := range claudeModels {
			list.Models = append(list.Models, Model{ID: id})
		}
		return list, nil
	case "codex":
		raw, err := runner.Read(ctx, CodexModels, env)
		if err != nil {
			return ModelList{}, errModels
		}
		return parseCodexModels(raw)
	case "grok":
		raw, err := runner.Read(ctx, GrokModels, env)
		if err != nil {
			return ModelList{}, errModels
		}
		return parseGrokModels(raw)
	case "agy":
		raw, err := runner.Read(ctx, AgyModels, env)
		if err != nil {
			return ModelList{}, errModels
		}
		return parseAgyModels(raw)
	}
	return ModelList{}, errModels
}

func parseCodexModels(raw []byte) (ModelList, error) {
	var reply struct {
		Data []struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Hidden  bool   `json:"hidden"`
			Default bool   `json:"isDefault"`
		} `json:"data"`
		Next *string `json:"nextCursor"`
	}
	if json.Unmarshal(raw, &reply) != nil {
		return ModelList{}, errModels
	}
	list := ModelList{Detail: "live codex model/list", Complete: reply.Next == nil}
	for _, m := range reply.Data {
		id := m.Model
		if id == "" {
			id = m.ID
		}
		if ValidModelID(id) {
			list.Models = append(list.Models, Model{ID: id, Default: m.Default, Hidden: m.Hidden})
		}
	}
	return list.nonEmpty()
}

func parseGrokModels(raw []byte) (ModelList, error) {
	var reply struct {
		Meta struct {
			State struct {
				Current   string `json:"currentModelId"`
				Available []struct {
					ID string `json:"modelId"`
				} `json:"availableModels"`
			} `json:"modelState"`
		} `json:"_meta"`
	}
	if json.Unmarshal(raw, &reply) != nil {
		return ModelList{}, errModels
	}
	list := ModelList{Detail: "live grok agent stdio initialize", Complete: true}
	for _, m := range reply.Meta.State.Available {
		if ValidModelID(m.ID) {
			list.Models = append(list.Models, Model{ID: m.ID, Default: m.ID == reply.Meta.State.Current})
		}
	}
	return list.nonEmpty()
}

// parseAgyModels reads "id<TAB>label" lines; everything else is ignored.
func parseAgyModels(raw []byte) (ModelList, error) {
	list := ModelList{Detail: "live agy models", Complete: true}
	for _, line := range strings.Split(string(raw), "\n") {
		id, label, ok := strings.Cut(strings.TrimRight(line, "\r"), "\t")
		if !ok || !ValidModelID(id) {
			continue
		}
		m := Model{ID: id}
		if label = strings.TrimSpace(label); modelLabel.MatchString(label) {
			m.Label = label
		}
		list.Models = append(list.Models, m)
	}
	return list.nonEmpty()
}

func (l ModelList) nonEmpty() (ModelList, error) {
	if len(l.Models) == 0 {
		return ModelList{}, errModels
	}
	return l, nil
}

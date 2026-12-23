package runner

import (
	"encoding/json"
	"strings"
)

// PlanSummary is what a plan changes, without any value: the counts as
// terraform's own "Plan:" line counts them, and the address and action of
// each changed resource. It is computed from `terraform show -json`, also
// for speculative plans, whose plan itself is not kept (T-1).
type PlanSummary struct {
	Additions    int `json:"additions"`
	Changes      int `json:"changes"`
	Destructions int `json:"destructions"`
	Imports      int `json:"imports"`
	// Resources lists at most MaxSummaryResources changes; Omitted counts
	// the others.
	Resources []ResourceChange `json:"resources"`
	Omitted   int              `json:"omitted"`
}

// ResourceChange is one changed resource: its address and one of the
// Action* values.
type ResourceChange struct {
	Address string `json:"address"`
	Action  string `json:"action"`
}

// Actions of a ResourceChange.
const (
	ActionCreate  = "create"
	ActionUpdate  = "update"
	ActionDelete  = "delete"
	ActionReplace = "replace"
	ActionForget  = "forget"
	ActionImport  = "import"
	ActionMove    = "move"
	ActionOther   = "other"
)

// MaxSummaryResources bounds PlanSummary.Resources.
const MaxSummaryResources = 5000

// planJSON is the part of the JSON plan the summary reads (Terraform's
// "JSON Output Format": resource_changes, each with address,
// previous_address, mode and change.actions / change.importing).
type planJSON struct {
	ResourceChanges []struct {
		Address         string `json:"address"`
		PreviousAddress string `json:"previous_address"`
		Mode            string `json:"mode"`
		Change          struct {
			Actions   []string        `json:"actions"`
			Importing json.RawMessage `json:"importing"`
		} `json:"change"`
	} `json:"resource_changes"`
}

// summarize reads the JSON plan. Data sources are left out: terraform's
// counts do not include them.
func summarize(doc []byte) (PlanSummary, error) {
	var p planJSON
	if err := json.Unmarshal(doc, &p); err != nil {
		return PlanSummary{}, err
	}
	s := PlanSummary{Resources: []ResourceChange{}}
	for _, rc := range p.ResourceChanges {
		if rc.Mode == "data" {
			continue
		}
		importing := len(rc.Change.Importing) > 0 && string(rc.Change.Importing) != "null"
		if importing {
			s.Imports++
		}
		action := ""
		switch strings.Join(rc.Change.Actions, ",") {
		case "create":
			s.Additions++
			action = ActionCreate
		case "update":
			s.Changes++
			action = ActionUpdate
		case "delete":
			s.Destructions++
			action = ActionDelete
		case "delete,create", "create,delete":
			s.Additions++
			s.Destructions++
			action = ActionReplace
		case "create,forget", "forget,create":
			s.Additions++
			action = ActionReplace
		case "forget":
			action = ActionForget
		case "no-op", "":
			switch {
			case importing:
				action = ActionImport
			case rc.PreviousAddress != "" && rc.PreviousAddress != rc.Address:
				action = ActionMove
			}
		default:
			action = ActionOther
		}
		if action == "" {
			continue
		}
		if len(s.Resources) >= MaxSummaryResources {
			s.Omitted++
			continue
		}
		s.Resources = append(s.Resources, ResourceChange{Address: rc.Address, Action: action})
	}
	return s, nil
}

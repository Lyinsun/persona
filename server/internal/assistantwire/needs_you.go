package assistantwire

// TodoLineOutsideDecidedExecuting describes an answered outside decision whose caller is still executing.
const TodoLineOutsideDecidedExecuting TodoLineKey = "outside_decided_executing"

// NeedsYouLifecycle is additive read metadata for question and outside-decision rows.
type NeedsYouLifecycle struct {
	OutsideExecuting   bool   `json:"outside_executing,omitempty"`
	OutsideOption      string `json:"outside_option,omitempty"`
	LifecycleProtected bool   `json:"lifecycle_protected,omitempty"`
	AskRootKey         string `json:"root_key,omitempty"`
}

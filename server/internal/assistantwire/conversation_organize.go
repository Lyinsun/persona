package assistantwire

import "github.com/nwverse/persona/server/internal/wireids"

// The routes of Organize chats (#32854): a proposal of groups for the recent Persona chats, which writes nothing, and
// one write that applies a whole group plan, the proposal or Undo's return to the groups from before it.
const (
	RouteConversationOrganize    = "POST /api/v1/assistant/conversations/organize"
	RouteConversationGroupsApply = "POST /api/v1/assistant/conversation-groups/apply"
)

func init() {
	Routes = append(Routes, RouteConversationOrganize, RouteConversationGroupsApply)
}

// CapabilityConversationOrganize is advertised by a manager that serves both routes; the hub turns the default
// manager's into the hello feature of the same name, which the clients wait for before offering Organize chats.
const CapabilityConversationOrganize = "conversation_organize"

// ConversationOrganizeHours are the windows Organize chats offers, in hours.
var ConversationOrganizeHours = []int{6, 12, 24}

// ConversationOrganizeRequest is RouteConversationOrganize's body: how many hours back to look, one of
// ConversationOrganizeHours.
type ConversationOrganizeRequest struct {
	Hours int `json:"hours"`
}

// ConversationOrganizeProposal answers RouteConversationOrganize. Considered counts the chats it looked at: the ones
// Recent shows that are in no group and were active in the window. Groups are the proposed groups, new ones and
// existing ones (Existing), each with its chats in Recent's order; a chat in none of them stays where it is. Too few
// chats to organize is an empty Groups with Considered saying how many there were. Nothing is saved until a client
// applies it with RouteConversationGroupsApply.
type ConversationOrganizeProposal struct {
	Hours      int                         `json:"hours"`
	Considered int                         `json:"considered"`
	Groups     []ConversationOrganizeGroup `json:"groups"`
}

// ConversationOrganizeGroup is one proposed group: its tag, its color, whether the list has it already, and its chats.
type ConversationOrganizeGroup struct {
	Tag           string                   `json:"tag"`
	Color         string                   `json:"color"`
	Existing      bool                     `json:"existing,omitempty"`
	Conversations []wireids.ConversationID `json:"conversations"`
}

// ConversationGroupsApply is RouteConversationGroupsApply's body. In one compare-and-save against
// ExpectedConversationGroups (required; [] is an empty snapshot, as for the other group writes) it replaces the group
// list with ConversationGroups and puts each chat of Moves into its group, "" taking it out of every group the old or
// the new list names. A move's group must be in ConversationGroups, and a chat moves at most once.
type ConversationGroupsApply struct {
	ConversationGroups         []ConversationGroup          `json:"conversation_groups,case:strict"`
	ExpectedConversationGroups []ConversationGroup          `json:"expected_conversation_groups,case:strict"`
	Moves                      []ConversationGroupPlacement `json:"moves"`
}

// ConversationGroupPlacement puts one chat into a group ("" takes it out of its group).
type ConversationGroupPlacement struct {
	ConversationID wireids.ConversationID `json:"conversation_id"`
	Group          string                 `json:"group"`
}

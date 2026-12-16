package infotag

import (
	"strings"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// background reports whether turns are all background turns: Persona's own automation started each, and nobody put
// words of their own into any. Every message in such a turn that the model read as the user's is an input Persona
// wrote on its own schedule: a supervision round, a scheduled task, a follow-up or patrol, an automatic continuation,
// a notice, a task's notice, or the system message of a supervision round or of lost tasks. A turn carrying the
// owner's words (or a picture, or their answer to a card), another conversation's message, an Inbox item, an
// extension's event, a meeting's batch or anything this cannot place is not one. It decides by each turn's own
// messages, not by who opened the conversation: the owner's channel and Lark chats are opened by something else too.
// Without turns there is nothing background: false.
func background(turns [][]proto.Item) bool {
	if len(turns) == 0 {
		return false
	}
	for _, turn := range turns {
		automated := false
		for _, it := range turn {
			if it.Role != "user" || it.ToolUseID != "" {
				continue
			}
			switch {
			case it.Kind == proto.KindImage:
				return false
			case it.Kind != proto.KindText || strings.TrimSpace(it.Text) == "":
				continue
			case !automatedInput(it):
				return false
			}
			automated = true
		}
		if !automated {
			return false
		}
	}
	return true
}

// automatedInput reports whether a message the model read as the user's is one Persona's own automation wrote (its
// provenance as prompts.ItemSource verifies it, else what Persona put in it, proto.Injected).
func automatedInput(it proto.Item) bool {
	if it.From != "" || it.Botmux != nil {
		return false
	}
	if src := prompts.ItemSource(it); src != nil {
		switch src.Kind {
		case proto.SourceSupervision, proto.SourcePatrol, proto.SourceFollowup, proto.SourceAutoContinue,
			proto.SourceScheduledTask:
			return true
		case proto.SourceNotice:
			return !src.OwnerSubscribed // a subscribed notice may carry the owner's own answer to a card
		}
		return false
	}
	in := it.Injected
	if in == nil && it.ClientMsgID == "" {
		in = prompts.ParseInjected(it.Text)
	}
	if in == nil {
		return false
	}
	switch in.Kind {
	case proto.InjectedTaskNotice, proto.InjectedFollowup:
		return true
	case proto.InjectedSystem:
		// Not ask_* (the owner's answers to a card) or inbox (someone's message).
		return in.State == "supervise" || in.State == "lost_tasks"
	}
	return false
}

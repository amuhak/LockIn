package llm

import (
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/mastery"
	"github.com/amuhak/lockin/internal/room"
)

func TestGenerationPromptHonoursRoomSettings(t *testing.T) {
	msgs := buildGenerationMessages(generationPromptInput{
		Target: mastery.TargetRecommendation{SkillKey: "tcp", Difficulty: 4},
		Settings: room.QuestionSettings{
			QuestionTypes: []string{"numeric", "ordering"},
			Difficulty:    "easy",
			TimerSec:      30,
		},
	})
	sys, user := msgs[0].Content, msgs[1].Content
	for _, want := range []string{`- "numeric":`, `- "ordering":`} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt lost allowed type line %q", want)
		}
	}
	for _, gone := range []string{`- "single":`, `- "multiple":`, `- "short_answer":`} {
		if strings.Contains(sys, gone) {
			t.Errorf("system prompt still shows disabled type line %q", gone)
		}
	}
	for _, want := range []string{"Allowed question types: numeric, ordering", "Difficulty: easy", "1-2", `"timer_sec": 30`} {
		if !strings.Contains(user, want) {
			t.Errorf("user prompt missing %q:\n%s", want, user)
		}
	}

	// AI-decided timer and adaptive difficulty; single stays as the shape reference for multiple.
	msgs = buildGenerationMessages(generationPromptInput{
		Settings: room.QuestionSettings{QuestionTypes: []string{"multiple"}, Difficulty: "adaptive"},
	})
	if !strings.Contains(msgs[0].Content, `- "single":`) || !strings.Contains(msgs[0].Content, `- "multiple":`) {
		t.Error("multiple-only room must keep the single schema line it is defined against")
	}
	if !strings.Contains(msgs[1].Content, "you decide") || !strings.Contains(msgs[1].Content, "adaptive") {
		t.Errorf("expected AI-timer + adaptive text:\n%s", msgs[1].Content)
	}

	// Legacy callers (no settings) keep the full prompt and no settings block.
	msgs = buildGenerationMessages(generationPromptInput{})
	if msgs[0].Content != generationSystemPrompt || strings.Contains(msgs[1].Content, "HOST SETTINGS") {
		t.Error("zero settings must leave the prompt unconstrained")
	}
}

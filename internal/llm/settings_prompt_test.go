package llm

import (
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/mastery"
	"github.com/amuhak/lockin/internal/question"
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

func TestHardRoomsGetTheirOwnRulesAndMoreTime(t *testing.T) {
	for difficulty, want := range map[string]struct {
		rules bool
		timer string
	}{
		"hard":     {true, "between 90 and 300"},
		"medium":   {false, "between 30 and 240"},
		"3":        {false, "between 30 and 240"},
		"4":        {true, "between 90 and 300"},
		"5":        {true, "Level 5 goes beyond the examples above"},
		"adaptive": {false, "between 30 and 240"},
	} {
		user := buildGenerationMessages(generationPromptInput{Settings: room.QuestionSettings{QuestionTypes: []string{"numeric"}, Difficulty: difficulty}})[1].Content
		if strings.Contains(user, "What hard means here") != want.rules || !strings.Contains(user, want.timer) {
			t.Errorf("%s: want hard rules %v and timer %q:\n%s", difficulty, want.rules, want.timer, user)
		}
	}
	// A host's fixed timer still wins.
	user := buildGenerationMessages(generationPromptInput{Settings: room.QuestionSettings{QuestionTypes: []string{"numeric"}, Difficulty: "hard", TimerSec: 60}})[1].Content
	if !strings.Contains(user, `"timer_sec": 60`) || strings.Contains(user, "between 90") {
		t.Errorf("fixed timer lost:\n%s", user)
	}
}

// Hard questions start with a "design" note that gives the trap away; it must not be stored.
func TestDesignNoteIsDropped(t *testing.T) {
	norm, errs := question.ValidateAndNormalize([]byte(`{"design":"SECRET trap","title":"Sum","skill":"s","difficulty":4,"type":"numeric","timer_sec":240,
		"prompt":"What is 40 + 2?","explanation":"Add.","answer":{"value":42,"expr":"40+2","tolerance":0.1}}`), nil, nil)
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	if strings.Contains(string(norm.CanonicalJSON), "SECRET") {
		t.Errorf("design note was stored: %s", norm.CanonicalJSON)
	}
}

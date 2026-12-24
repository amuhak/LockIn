package llm

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/amuhak/lockin/internal/mastery"
)

const (
	// failedSkillRest is how many accepted questions a skill sits out after every attempt at a
	// new question on it was rejected.
	failedSkillRest = 10
	// typeWindow is how many recent questions preferredType looks at.
	typeWindow = 12
	// maxSkillStems and skillStemChars bound the "already asked on this skill" list.
	maxSkillStems  = 6
	skillStemChars = 220
)

type restingSkill struct {
	key  string
	left int // accepted questions it still sits out
}

// restSkill makes targeting pass over skill in roomID for the next failedSkillRest questions.
func (e *Engine) restSkill(roomID, skill string) {
	e.restMu.Lock()
	defer e.restMu.Unlock()
	rest := slices.DeleteFunc(e.resting[roomID], func(r restingSkill) bool { return r.key == skill })
	e.resting[roomID] = append(rest, restingSkill{skill, failedSkillRest})
}

// restingSkills lists the room's resting skills, longest-resting first.
func (e *Engine) restingSkills(roomID string) []string {
	e.restMu.Lock()
	defer e.restMu.Unlock()
	out := make([]string, 0, len(e.resting[roomID]))
	for _, r := range e.resting[roomID] {
		out = append(out, r.key)
	}
	return out
}

// tickRestingSkills counts one accepted question towards every rest in roomID.
func (e *Engine) tickRestingSkills(roomID string) {
	e.restMu.Lock()
	defer e.restMu.Unlock()
	rest := e.resting[roomID]
	for i := range rest {
		rest[i].left--
	}
	e.resting[roomID] = slices.DeleteFunc(rest, func(r restingSkill) bool { return r.left <= 0 })
}

// drilledLearner is the learner a question is written for, or one of them for a shared weak spot.
func drilledLearner(t mastery.TargetRecommendation) string {
	if t.TargetUserID == "" && len(t.TargetUserIDs) > 0 {
		return t.TargetUserIDs[0]
	}
	return t.TargetUserID
}

// recentSkillStems returns the openings of the room's latest questions on skill, without the ones
// learner missed and may meet again in another form.
func (e *Engine) recentSkillStems(roomID, skill, learner string) []string {
	if e.db == nil {
		return nil
	}
	prompts, err := e.db.ListRecentSkillPrompts(roomID, skill, learner, maxSkillStems)
	if err != nil {
		return nil
	}
	for i, p := range prompts {
		prompts[i] = truncateChars(strings.Join(strings.Fields(p), " "), skillStemChars)
	}
	return prompts
}

// preferredType picks the allowed type furthest below its share of the room's recent questions,
// or "" when only one type is allowed. Left alone, models write almost only single and numeric.
func (e *Engine) preferredType(roomID string, allowed []string) string {
	if len(allowed) < 2 || e.db == nil {
		return ""
	}
	rows, err := e.db.ListRecentDedupInfo(roomID, typeWindow)
	if err != nil {
		return ""
	}
	recent := make([]string, 0, len(rows))
	for _, r := range rows {
		recent = append(recent, r.QType)
	}
	return pickType(allowed, recent)
}

// typeShare weights the types that suit most skills higher than the rest.
func typeShare(t string) int {
	switch t {
	case "single":
		return 3
	case "multiple", "short_answer":
		return 2
	}
	return 1
}

func pickType(allowed, recent []string) string {
	best, bestLoad := "", 0.0
	for _, t := range allowed {
		n := 0
		for _, r := range recent {
			if r == t {
				n++
			}
		}
		// A type used most recently waits its turn on ties.
		load := float64(n) / float64(typeShare(t))
		if len(recent) > 0 && recent[0] == t {
			load += 0.01
		}
		if best == "" || load < bestLoad {
			best, bestLoad = t, load
		}
	}
	if !slices.Contains(allowed, best) {
		return ""
	}
	return best
}

var notKeyCharRe = regexp.MustCompile(`[^a-z0-9]+`)

// withSkillKey puts the room's own key in a generated question's "skill". Models sometimes write
// the display name, which would count as another skill and escape its rest and its mastery.
func (e *Engine) withSkillKey(roomID string, raw []byte) []byte {
	var q map[string]json.RawMessage
	var skill string
	if json.Unmarshal(raw, &q) != nil || json.Unmarshal(q["skill"], &skill) != nil || strings.TrimSpace(skill) == "" {
		return raw
	}
	key := strings.TrimSpace(skill)
	slug := strings.Trim(notKeyCharRe.ReplaceAllString(strings.ToLower(key), "_"), "_")
	known := ""
	if e.db != nil {
		skills, _ := e.db.ListRoomSkills(roomID)
		for _, s := range skills {
			if s.SkillKey == key {
				return raw
			}
			if s.SkillKey == slug || strings.EqualFold(s.DisplayName, key) {
				known = s.SkillKey
			}
		}
	}
	switch {
	case known != "":
		key = known
	case slug != "":
		key = slug
	default:
		return raw // a name without Latin letters or digits
	}
	q["skill"], _ = json.Marshal(key)
	out, err := json.Marshal(q)
	if err != nil {
		return raw
	}
	return out
}

// questionAngles are ways to ask about one skill again. Told only to use a different idea, the
// writer comes back to the one it had.
var questionAngles = []string{
	"what goes wrong when it is misused, or when one assumption stops holding",
	"when to choose it over its closest alternative, and when not to",
	"a symptom someone observes in practice, asking for the cause",
	"the difference from the thing it is most often confused with",
	"why it works: what makes its key property hold",
	"a short concrete situation, asking what happens next",
	"what it costs or gives up, and where that cost comes from",
}

// shuffledAngles returns the angles in random order.
func (e *Engine) shuffledAngles() []string {
	out := slices.Clone(questionAngles)
	e.rngMu.Lock()
	defer e.rngMu.Unlock()
	e.rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

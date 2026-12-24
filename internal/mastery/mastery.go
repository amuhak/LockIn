// Package mastery implements adaptive skill selection policies and cross-room
// mastery rollups for LockIn's study rooms.
package mastery

import (
	"hash/fnv"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/amuhak/lockin/internal/db"
)

const (
	defaultMastery    = 0.30
	defaultDifficulty = 2
	weakThreshold     = 0.65

	// PolicySharedThenRotate is the default targeting policy: drill a skill every active
	// player is weak at first, then each player's own weak spots in turn.
	PolicySharedThenRotate = "shared_then_rotate"

	// sharedWeakThreshold is the mastery below which a player counts as weak at a skill for
	// the shared-weak-spot check (they must also have attempted it).
	sharedWeakThreshold = 0.5
	// noteSkillMaxMastery caps the "prefer a skill with an active misconception" rule so a
	// nearly mastered skill never outranks a clearly weaker one.
	noteSkillMaxMastery = 0.9

	// GeneralSkill stands in while a room has no topics yet. It has no material of its own, so
	// it is never drilled once real topics exist.
	GeneralSkill = "general"

	reasonSharedWeakSpot = "shared weak spot"
	// ReasonDrilling is the reason for a one-learner turn of shared_then_rotate.
	ReasonDrilling = "drilling one learner"
)

// TargetRecommendation identifies the next recommended skill, difficulty, and
// focus player selected by a room's targeting policy.
type TargetRecommendation struct {
	SkillKey     string `json:"skill_key"`
	DisplayName  string `json:"display_name"`
	Difficulty   int    `json:"difficulty"`
	TargetUserID string `json:"target_user_id"`
	// TargetUserIDs lists every learner the question is aimed at when it targets a group
	// (shared weak spot). Empty for single-learner targets.
	TargetUserIDs []string `json:"target_user_ids,omitempty"`
	// Reason is the policy name, or for shared_then_rotate a fixed human reason: "shared weak
	// spot" or "drilling one learner". It never carries a display name (names reach models
	// only inside untrusted frames).
	Reason     string  `json:"reason"`
	AvgMastery float64 `json:"avg_mastery"`
}

// Options carries optional context for SelectTargetWith.
type Options struct {
	// ActiveNotes maps user ID -> skill key -> number of active misconception notes.
	ActiveNotes map[string]map[string]int
	// RecentSkills lists the skills of the room's latest questions, newest first. They rest for
	// a few questions so a weak skill is drilled interleaved with others, not back to back.
	RecentSkills []string
	// AskedCounts maps skill key -> questions the room has generated on it. Among skills a learner
	// has not answered, the least asked goes first, so skipped questions don't recirculate.
	AskedCounts map[string]int
	// FreshPassages maps skill key -> passages of the material that teach it, each counting less the
	// more the room has been asked about it. Of two untried skills the higher goes first, so central
	// topics lead (they fill the most passages) and one that overlaps an asked topic waits.
	FreshPassages map[string]float64
	// FileAskedCounts maps skill key -> questions the room has generated on the file the skill
	// comes from. Between equally fresh skills it keeps one file from filling the early turns.
	FileAskedCounts map[string]int
	// Answers are the room's recent scored answers, oldest first. They set each learner's level.
	Answers []db.AnswerRow
	// Avoid lists skills to pass over, longest-avoided first: the brain just failed to write a
	// usable new question on them, and would likely fail the same way again.
	Avoid []string
}

// dropAvoided removes the avoided skills. When that would leave nothing it keeps the one avoided
// longest, so a small room cycles through its skills instead of sticking to one.
func dropAvoided(candidates []candidateSkill, avoid []string) []candidateSkill {
	if len(avoid) == 0 {
		return candidates
	}
	out := make([]candidateSkill, 0, len(candidates))
	for _, c := range candidates {
		if !slices.Contains(avoid, c.key) {
			out = append(out, c)
		}
	}
	if len(out) > 0 {
		return out
	}
	for _, key := range avoid {
		for _, c := range candidates {
			if c.key == key {
				return []candidateSkill{c}
			}
		}
	}
	return candidates
}

// MaxSkillRest is the most questions a skill sits out after being asked. At 3, a play-test room
// with 84 skills covered 22 in 41 questions, with near copies of the same few after every miss.
const MaxSkillRest = 10

// restRecentSkills drops the most recently asked skills from candidates. Rooms with few skills
// rest fewer (none below three), so targeting still has a real choice.
func restRecentSkills(candidates []candidateSkill, recent []string) []candidateSkill {
	n := min(MaxSkillRest, (len(candidates)-1)/2, len(recent))
	if n <= 0 {
		return candidates
	}
	resting := make(map[string]bool, n)
	for _, key := range recent[:n] {
		resting[key] = true
	}
	out := make([]candidateSkill, 0, len(candidates))
	for _, c := range candidates {
		if !resting[c.key] {
			out = append(out, c)
		}
	}
	return out
}

// skillOrder is a stable per-learner shuffle of skills, so untried skills are not introduced
// alphabetically (which would walk one corner of the subject at a time).
func skillOrder(userID, skillKey string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(userID + "\x00" + skillKey))
	return h.Sum64()
}

// SkillRollup summarizes a user's cross-room mastery state for a single skill.
type SkillRollup struct {
	SkillKey     string  `json:"skill_key"`
	Mastery      float64 `json:"mastery"`
	Difficulty   int     `json:"difficulty"`
	Attempts     int     `json:"attempts"`
	RoomsCount   int     `json:"rooms_count"`
	LastMissNote string  `json:"last_miss_note,omitempty"`
}

type userSkillState struct {
	mastery    float64
	difficulty int
	attempts   int
}

type candidateSkill struct {
	key         string
	displayName string
	stage       int
	onExam      bool
}

// Skills a learner has tried before core and advanced ones are in reach whatever their level: a
// learner who struggles starts on the foundations but still gets to see the whole subject.
const (
	triedForCore     = 10
	triedForAdvanced = 30
)

// tooEarly is how many stages ahead of the learner an untried skill is. Up to level 2 only
// foundations are in reach, at level 3 core skills too, and from level 4 everything is.
func (c candidateSkill) tooEarly(level, tried int) int {
	reach := max(1, level-1)
	if tried >= triedForAdvanced {
		reach = 3
	} else if tried >= triedForCore {
		reach = max(2, reach)
	}
	return max(0, c.stage-reach)
}

// examFirst ranks a skill that is early stages too early, lowest first.
func (c candidateSkill) examFirst(early int) int {
	if c.onExam {
		return 2 * early // 0, 2, 4
	}
	return 2*early + 3 // 3, 5, 7
}

// SelectTarget chooses the next skill and difficulty to target based on policy
// ("shared_then_rotate", "weakest_active", "rotating_focus", or "group_average"), active
// players, room skills, mastery rows, and the current turn index.
func SelectTarget(
	policy string,
	activeUserIDs []string,
	skills []db.RoomSkillRow,
	mastery []db.MasteryRow,
	turnIndex int,
) TargetRecommendation {
	return SelectTargetWith(policy, activeUserIDs, skills, mastery, turnIndex, Options{})
}

// SelectTargetWith is SelectTarget with optional display names and misconception counts.
func SelectTargetWith(
	policy string,
	activeUserIDs []string,
	skills []db.RoomSkillRow,
	mastery []db.MasteryRow,
	turnIndex int,
	opts Options,
) TargetRecommendation {
	candidates := buildCandidateSkills(skills, mastery)
	if len(candidates) == 0 {
		return TargetRecommendation{
			SkillKey:   GeneralSkill,
			Difficulty: defaultDifficulty,
			Reason:     "default",
		}
	}

	candidates = restRecentSkills(dropAvoided(candidates, opts.Avoid), opts.RecentSkills)

	userSet, states := indexMasteryStates(mastery, opts.Answers)
	users := normalizeUsers(activeUserIDs, userSet)

	switch strings.TrimSpace(policy) {
	case PolicySharedThenRotate:
		return selectSharedThenRotate(candidates, users, states, turnIndex, opts)
	case "rotating_focus":
		return selectRotatingFocus(candidates, users, states, turnIndex)
	case "group_average":
		return selectGroupAverage(candidates, users, states)
	default:
		return selectWeakestActive(candidates, users, states)
	}
}

// RollupUserMastery aggregates cross-room mastery rows per skill_key and returns
// them sorted ascending by Mastery (ties broken by SkillKey).
func RollupUserMastery(rows []db.MasteryRow) []SkillRollup {
	type accum struct {
		rooms           map[string]struct{}
		attempts        int
		weightedMastery float64
		weightedDiff    float64
		sumMastery      float64
		sumDiff         int
		count           int
		lastNote        string
		lastNoteUpdated int64
	}

	bySkill := make(map[string]*accum)
	for _, r := range rows {
		key := strings.TrimSpace(r.SkillKey)
		if key == "" {
			continue
		}
		acc, ok := bySkill[key]
		if !ok {
			acc = &accum{
				rooms:           make(map[string]struct{}),
				lastNoteUpdated: -1,
			}
			bySkill[key] = acc
		}

		acc.rooms[r.RoomID] = struct{}{}
		if r.Attempts > 0 {
			acc.attempts += r.Attempts
			acc.weightedMastery += r.Mastery * float64(r.Attempts)
			acc.weightedDiff += float64(clampDifficulty(r.Difficulty)) * float64(r.Attempts)
		}
		acc.sumMastery += r.Mastery
		acc.sumDiff += clampDifficulty(r.Difficulty)
		acc.count++

		if r.LastMissNote != nil && *r.LastMissNote != "" && r.UpdatedAt >= acc.lastNoteUpdated {
			acc.lastNote = *r.LastMissNote
			acc.lastNoteUpdated = r.UpdatedAt
		}
	}

	out := make([]SkillRollup, 0, len(bySkill))
	for key, acc := range bySkill {
		var avgMastery float64
		var avgDiff int
		if acc.attempts > 0 {
			avgMastery = acc.weightedMastery / float64(acc.attempts)
			avgDiff = clampDifficulty(int(math.Round(acc.weightedDiff / float64(acc.attempts))))
		} else {
			avgMastery = acc.sumMastery / float64(acc.count)
			avgDiff = clampDifficulty(int(math.Round(float64(acc.sumDiff) / float64(acc.count))))
		}

		out = append(out, SkillRollup{
			SkillKey:     key,
			Mastery:      avgMastery,
			Difficulty:   avgDiff,
			Attempts:     acc.attempts,
			RoomsCount:   len(acc.rooms),
			LastMissNote: acc.lastNote,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Mastery != out[j].Mastery {
			return out[i].Mastery < out[j].Mastery
		}
		return out[i].SkillKey < out[j].SkillKey
	})
	return out
}

func buildCandidateSkills(skills []db.RoomSkillRow, mastery []db.MasteryRow) []candidateSkill {
	displayByKey := make(map[string]string, len(skills)+len(mastery))
	byKey := make(map[string]db.RoomSkillRow, len(skills))
	for _, s := range skills {
		key := strings.TrimSpace(s.SkillKey)
		if key == "" {
			continue
		}
		disp := strings.TrimSpace(s.DisplayName)
		if disp == "" {
			disp = key
		}
		displayByKey[key] = disp
		byKey[key] = s
	}
	for _, m := range mastery {
		key := strings.TrimSpace(m.SkillKey)
		if key == "" || key == GeneralSkill && len(displayByKey) > 0 {
			continue
		}
		if _, exists := displayByKey[key]; !exists {
			displayByKey[key] = key
		}
	}

	out := make([]candidateSkill, 0, len(displayByKey))
	for k, d := range displayByKey {
		out = append(out, candidateSkill{key: k, displayName: d, stage: byKey[k].Stage, onExam: byKey[k].OnExam})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].key < out[j].key
	})
	return out
}

type userSkillKey struct {
	userID   string
	skillKey string
}

// levelAfter moves a learner's level by one answer at the given difficulty. A right answer raises
// it only if the question was not below it, and never lowers it: getting an easy question right
// says nothing against a strong learner. rightBefore counts the right answers just before this one
// (-1: this is the first answer of all).
//
// A miss costs a full level, a right answer earns half of one until three came before it. With equal
// steps the level settles where half the answers are wrong, and lucky guesses are among the right
// ones: a play-tester answering as a beginner stayed at levels 4 and 5.
func levelAfter(level float64, difficulty int, score float64, rightBefore int) float64 {
	up := 0.5
	if rightBefore < 0 || rightBefore >= 3 {
		up = 1
	}
	d := float64(clampDifficulty(difficulty))
	switch {
	case score >= 0.9 && level < d+1:
		level += up
	case score < 0.5 && level > d-1:
		level--
	}
	return min(max(level, 1), 5)
}

// learnerLevel is what a learner's recent answers in a room say about them, over all topics.
type learnerLevel struct {
	now   float64
	topic map[string]topicAnswer
}

// topicAnswer is what a learner's last answer on a topic left: the level they showed on it, and
// their overall level then.
type topicAnswer struct{ shown, overall float64 }

func learnerLevels(answers []db.AnswerRow) map[string]*learnerLevel {
	out := map[string]*learnerLevel{}
	run := map[string]int{} // right answers in a row, per learner
	for _, a := range answers {
		l := out[a.UserID]
		if l == nil {
			l = &learnerLevel{now: defaultDifficulty, topic: map[string]topicAnswer{}}
			out[a.UserID] = l
		}
		before, seen := run[a.UserID]
		if !seen {
			before = -1
		}
		l.now = levelAfter(l.now, a.Difficulty, a.Score, before)
		if a.Score >= 0.9 {
			run[a.UserID]++
		} else {
			run[a.UserID] = 0
		}
		shown := float64(clampDifficulty(a.Difficulty))
		if a.Score < 0.5 {
			shown--
		}
		l.topic[a.SkillKey] = topicAnswer{shown, l.now}
	}
	return out
}

// topicLevel lifts the level a topic was left at by as much as the learner has risen since, so a
// topic missed weeks ago does not come back at the level of a beginner. It stays within one level
// above the learner, so a topic rated high does not outlast a losing streak either.
func (l *learnerLevel) topicLevel(skill string, stored int) int {
	last, ok := l.topic[skill]
	if !ok { // answered before the answers looked at
		last = topicAnswer{float64(stored), defaultDifficulty}
	}
	lifted := last.shown
	if rise := l.now - last.overall; rise > 0 {
		lifted = max(lifted, min(lifted+rise, l.now))
	}
	level := max(stored, int(math.Round(lifted)))
	return clampDifficulty(min(level, int(math.Round(l.now))+1))
}

// indexMasteryStates indexes the rows by learner and skill. The entry with an empty skill key holds
// the learner's state for skills they have not tried.
func indexMasteryStates(mastery []db.MasteryRow, answers []db.AnswerRow) (map[string]struct{}, map[userSkillKey]userSkillState) {
	levels := learnerLevels(answers)
	userSet := make(map[string]struct{})
	states := make(map[userSkillKey]userSkillState, len(mastery))
	for _, m := range mastery {
		uid := strings.TrimSpace(m.UserID)
		skey := strings.TrimSpace(m.SkillKey)
		if uid == "" || skey == "" {
			continue
		}
		userSet[uid] = struct{}{}
		difficulty := clampDifficulty(m.Difficulty)
		if l := levels[uid]; l != nil {
			difficulty = l.topicLevel(skey, difficulty)
		}
		states[userSkillKey{userID: uid, skillKey: skey}] = userSkillState{
			mastery:    m.Mastery,
			difficulty: difficulty,
			attempts:   m.Attempts,
		}
	}
	for uid, l := range levels {
		states[userSkillKey{userID: uid}] = userSkillState{mastery: defaultMastery, difficulty: clampDifficulty(int(math.Round(l.now)))}
	}
	return userSet, states
}

func normalizeUsers(activeUserIDs []string, fallbackSet map[string]struct{}) []string {
	seen := make(map[string]struct{})
	var users []string
	for _, uid := range activeUserIDs {
		uid = strings.TrimSpace(uid)
		if uid == "" {
			continue
		}
		if _, ok := seen[uid]; ok {
			continue
		}
		seen[uid] = struct{}{}
		users = append(users, uid)
	}
	if len(users) == 0 && len(fallbackSet) > 0 {
		for uid := range fallbackSet {
			users = append(users, uid)
		}
	}
	sort.Strings(users)
	return users
}

func lookupState(states map[userSkillKey]userSkillState, userID, skillKey string) userSkillState {
	if st, ok := states[userSkillKey{userID: userID, skillKey: skillKey}]; ok {
		return st
	}
	if st, ok := states[userSkillKey{userID: userID}]; ok {
		return st
	}
	return userSkillState{
		mastery:    defaultMastery,
		difficulty: defaultDifficulty,
	}
}

func computeSkillAvgMastery(states map[userSkillKey]userSkillState, users []string, skillKey string) float64 {
	if len(users) == 0 {
		return defaultMastery
	}
	var sum float64
	for _, uid := range users {
		sum += lookupState(states, uid, skillKey).mastery
	}
	return sum / float64(len(users))
}

// selectSharedThenRotate drills a skill every active player is weak at (two or more active
// players, each with attempts and mastery below sharedWeakThreshold) before anything else.
// Otherwise it rotates over the active players: turn N aims at player N mod len(users) and
// picks their weakest skill, preferring a skill with an active misconception note, except that
// two of three turns of a player introduce a skill they have not tried, foundations first.
func selectSharedThenRotate(
	candidates []candidateSkill,
	users []string,
	states map[userSkillKey]userSkillState,
	turnIndex int,
	opts Options,
) TargetRecommendation {
	if len(users) == 0 {
		first := candidates[0]
		return TargetRecommendation{
			SkillKey:    first.key,
			DisplayName: first.displayName,
			Difficulty:  defaultDifficulty,
			Reason:      PolicySharedThenRotate,
			AvgMastery:  defaultMastery,
		}
	}

	idx := turnIndex % len(users)
	if idx < 0 {
		idx += len(users)
	}
	focus := users[idx]

	// Two of three turns of a learner go to a skill they have not tried, if any is left. Otherwise a
	// learner who keeps missing would circle the same few weak skills and never see the rest.
	explore := false
	if (turnIndex/len(users))%3 != 0 {
		for _, c := range candidates {
			if lookupState(states, focus, c.key).attempts == 0 {
				explore = true
				break
			}
		}
	}

	if len(users) >= 2 && !explore {
		var best TargetRecommendation
		found := false
		for _, c := range candidates {
			shared := true
			var sumM, sumD float64
			for _, uid := range users {
				st := lookupState(states, uid, c.key)
				if st.attempts <= 0 || st.mastery >= sharedWeakThreshold {
					shared = false
					break
				}
				sumM += st.mastery
				sumD += float64(st.difficulty)
			}
			if !shared {
				continue
			}
			avg := sumM / float64(len(users))
			if !found || avg < best.AvgMastery {
				found = true
				best = TargetRecommendation{
					SkillKey:      c.key,
					DisplayName:   c.displayName,
					Difficulty:    clampDifficulty(int(math.Round(sumD / float64(len(users))))),
					TargetUserIDs: append([]string(nil), users...),
					Reason:        reasonSharedWeakSpot,
					AvgMastery:    avg,
				}
			}
		}
		if found {
			return best
		}
	}

	// Tiers: -1 untried on an explore turn, 0 active misconception (and not nearly mastered),
	// 1 attempted and weak, 2 never attempted (default mastery is a prior, not evidence),
	// 3 attempted and not weak.
	tier := func(c candidateSkill, st userSkillState) int {
		switch {
		case explore && st.attempts == 0:
			return -1
		case opts.ActiveNotes[focus][c.key] > 0 && st.mastery < noteSkillMaxMastery:
			return 0
		case st.attempts > 0 && st.mastery < sharedWeakThreshold:
			return 1
		case st.attempts == 0:
			return 2
		default:
			return 3
		}
	}
	tried := 0
	for key, st := range states {
		if key.userID == focus && st.attempts > 0 {
			tried++
		}
	}
	var chosen candidateSkill
	var chosenState userSkillState
	chosenTier := 0
	for i, c := range candidates {
		st := lookupState(states, focus, c.key)
		t := tier(c, st)
		better := i == 0 || t < chosenTier || (t == chosenTier && st.mastery < chosenState.mastery)
		if !better && t == chosenTier && st.attempts == 0 && chosenState.attempts == 0 && st.mastery == chosenState.mastery {
			// A skill on a practice exam goes before the others, and one stage sooner: the
			// foundations on the exam, then its core skills, then the other foundations.
			early, chosenEarly := c.tooEarly(st.difficulty, tried), chosen.tooEarly(st.difficulty, tried)
			if a, b := c.examFirst(early), chosen.examFirst(chosenEarly); a != b {
				better = a < b
			} else if a, b := opts.AskedCounts[c.key], opts.AskedCounts[chosen.key]; a != b {
				better = a < b
			} else if a, b := opts.FreshPassages[c.key], opts.FreshPassages[chosen.key]; a != b {
				better = a > b
			} else if a, b := opts.FileAskedCounts[c.key], opts.FileAskedCounts[chosen.key]; a != b {
				better = a < b
			} else {
				better = skillOrder(focus, c.key) < skillOrder(focus, chosen.key)
			}
		}
		if better {
			chosen, chosenState, chosenTier = c, st, t
		}
	}

	return TargetRecommendation{
		SkillKey:     chosen.key,
		DisplayName:  chosen.displayName,
		Difficulty:   clampDifficulty(chosenState.difficulty),
		TargetUserID: focus,
		Reason:       ReasonDrilling,
		AvgMastery:   computeSkillAvgMastery(states, users, chosen.key),
	}
}

func selectWeakestActive(
	candidates []candidateSkill,
	users []string,
	states map[userSkillKey]userSkillState,
) TargetRecommendation {
	if len(users) == 0 {
		first := candidates[0]
		return TargetRecommendation{
			SkillKey:    first.key,
			DisplayName: first.displayName,
			Difficulty:  defaultDifficulty,
			Reason:      "weakest_active",
			AvgMastery:  defaultMastery,
		}
	}

	var best TargetRecommendation
	bestMin := math.Inf(1)
	bestHasWeak := false
	bestSet := false

	for _, c := range candidates {
		minM := math.Inf(1)
		weakestUID := ""
		weakestDiff := defaultDifficulty
		var sumM float64

		for _, uid := range users {
			st := lookupState(states, uid, c.key)
			sumM += st.mastery
			if st.mastery < minM {
				minM = st.mastery
				weakestUID = uid
				weakestDiff = st.difficulty
			}
		}

		avgM := sumM / float64(len(users))
		hasWeak := minM < weakThreshold

		better := !bestSet ||
			(hasWeak && !bestHasWeak) ||
			(hasWeak == bestHasWeak && minM < bestMin) ||
			(hasWeak == bestHasWeak && minM == bestMin && avgM < best.AvgMastery)

		if better {
			bestSet = true
			bestHasWeak = hasWeak
			bestMin = minM
			best = TargetRecommendation{
				SkillKey:     c.key,
				DisplayName:  c.displayName,
				Difficulty:   clampDifficulty(weakestDiff),
				TargetUserID: weakestUID,
				Reason:       "weakest_active",
				AvgMastery:   avgM,
			}
		}
	}
	return best
}

func selectRotatingFocus(
	candidates []candidateSkill,
	users []string,
	states map[userSkillKey]userSkillState,
	turnIndex int,
) TargetRecommendation {
	if len(users) == 0 {
		first := candidates[0]
		return TargetRecommendation{
			SkillKey:    first.key,
			DisplayName: first.displayName,
			Difficulty:  defaultDifficulty,
			Reason:      "rotating_focus",
			AvgMastery:  defaultMastery,
		}
	}

	sorted := append([]string(nil), users...)
	sort.Strings(sorted)
	idx := turnIndex % len(sorted)
	if idx < 0 {
		idx += len(sorted)
	}
	focusUID := sorted[idx]

	var chosen candidateSkill
	chosenState := userSkillState{mastery: math.Inf(1), difficulty: defaultDifficulty}
	for i, c := range candidates {
		st := lookupState(states, focusUID, c.key)
		if i == 0 || st.mastery < chosenState.mastery {
			chosen = c
			chosenState = st
		}
	}

	return TargetRecommendation{
		SkillKey:     chosen.key,
		DisplayName:  chosen.displayName,
		Difficulty:   clampDifficulty(chosenState.difficulty),
		TargetUserID: focusUID,
		Reason:       "rotating_focus",
		AvgMastery:   computeSkillAvgMastery(states, sorted, chosen.key),
	}
}

func selectGroupAverage(
	candidates []candidateSkill,
	users []string,
	states map[userSkillKey]userSkillState,
) TargetRecommendation {
	if len(users) == 0 {
		first := candidates[0]
		return TargetRecommendation{
			SkillKey:    first.key,
			DisplayName: first.displayName,
			Difficulty:  defaultDifficulty,
			Reason:      "group_average",
			AvgMastery:  defaultMastery,
		}
	}

	var best TargetRecommendation
	bestAvg := math.Inf(1)
	bestSet := false

	for _, c := range candidates {
		var sumM float64
		var sumDiff float64
		for _, uid := range users {
			st := lookupState(states, uid, c.key)
			sumM += st.mastery
			sumDiff += float64(st.difficulty)
		}
		avgM := sumM / float64(len(users))
		roundedDiff := clampDifficulty(int(math.Round(sumDiff / float64(len(users)))))

		if !bestSet || avgM < bestAvg {
			bestSet = true
			bestAvg = avgM
			best = TargetRecommendation{
				SkillKey:    c.key,
				DisplayName: c.displayName,
				Difficulty:  roundedDiff,
				Reason:      "group_average",
				AvgMastery:  avgM,
			}
		}
	}
	return best
}

func clampDifficulty(d int) int {
	if d < 1 {
		return 1
	}
	if d > 5 {
		return 5
	}
	return d
}

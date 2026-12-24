package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/profile"
	"github.com/amuhak/lockin/internal/room"
)

type learnerFixture struct {
	hostedRoomFixture
	ann, bo, carol         *http.Client
	annID, boID            string
	agentHdr, otherTokenHd map[string]string
	hub                    *room.Hub
}

func joinMember(t *testing.T, c *http.Client, base, name string) string {
	t.Helper()
	r, raw := doReq(t, c, "POST", base+"/join", map[string]string{"display_name": name}, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("join %s: %d %s", name, r.StatusCode, raw)
	}
	var out struct {
		Me room.UserView `json:"me"`
	}
	_ = json.Unmarshal(raw, &out)
	return out.Me.ID
}

func newLearnerFixture(t *testing.T) learnerFixture {
	t.Helper()
	srv, ts := newHostedTestServer(t)
	owner := registerAccount(t, ts, "owner")
	fx := learnerFixture{hostedRoomFixture: newHostedRoom(t, srv, ts, owner, "Weak spots", true)}
	fx.ann, fx.bo, fx.carol = registerAccount(t, ts, "ann"), registerAccount(t, ts, "bob"), registerAccount(t, ts, "carol")
	fx.annID = joinMember(t, fx.ann, fx.roomBase, "ann")
	fx.boID = joinMember(t, fx.bo, fx.roomBase, "bob")
	fx.agentHdr = map[string]string{"Authorization": "Bearer " + fx.token}
	hub, err := srv.mgr.GetOrLoad(fx.roomID)
	if err != nil {
		t.Fatal(err)
	}
	fx.hub = hub

	other := newHostedRoom(t, srv, ts, owner, "Other room", true)
	fx.otherTokenHd = map[string]string{"Authorization": "Bearer " + other.token}
	return fx
}

type weakSpotsResp struct {
	Skills  []room.WeakSpotSkill `json:"skills"`
	Covered int                  `json:"topics_covered"`
	Total   int                  `json:"topics_total"`
}

func getWeakSpots(t *testing.T, fx learnerFixture, c *http.Client) (int, weakSpotsResp) {
	t.Helper()
	r, raw := doReq(t, c, "GET", fx.roomBase+"/weak-spots", nil, nil)
	var out weakSpotsResp
	if r.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode weak-spots: %v: %s", err, raw)
		}
	}
	return r.StatusCode, out
}

func noteIDs(w weakSpotsResp) []int64 {
	var ids []int64
	for _, s := range w.Skills {
		for _, n := range s.Notes {
			ids = append(ids, n.ID)
		}
	}
	return ids
}

func TestWeakSpotsAreOwnOnlyAndDismissIsOwnerOnly(t *testing.T) {
	fx := newLearnerFixture(t)
	d := fx.srv.db
	annNote, _, _ := d.AddMisconception(fx.annID, fx.roomID, "eig", "Mixes up eigenvalue and eigenvector", 0)
	boNote, _, _ := d.AddMisconception(fx.boID, fx.roomID, "eig", "Bo thinks eigenvalues are always positive", 0)
	_ = d.UpdateUserSkillMastery(fx.annID, fx.roomID, "eig", 0.0, "")

	if err := d.UpsertRoomSkillsMergeOnly(fx.roomID, []db.RoomSkillRow{{RoomID: fx.roomID, SkillKey: "eig", DisplayName: "Eigenvalues"}, {RoomID: fx.roomID, SkillKey: "svd", DisplayName: "SVD"}}); err != nil {
		t.Fatal(err)
	}

	// Each learner sees only their own notes, grouped by skill with mastery.
	code, aw := getWeakSpots(t, fx, fx.ann)
	if code != http.StatusOK || len(aw.Skills) != 1 || len(aw.Skills[0].Notes) != 1 || aw.Skills[0].Notes[0].ID != annNote.ID {
		t.Fatalf("ann sees %+v (status %d)", aw, code)
	}
	if aw.Covered != 1 || aw.Total != 2 {
		t.Fatalf("ann covered %d of %d topics, want 1 of 2", aw.Covered, aw.Total)
	}
	if _, bw := getWeakSpots(t, fx, fx.bo); bw.Covered != 0 || bw.Total != 2 {
		t.Fatalf("bo covered %d of %d topics, want 0 of 2", bw.Covered, bw.Total)
	}
	if aw.Skills[0].SkillKey != "eig" || aw.Skills[0].Attempts != 1 || aw.Skills[0].Notes[0].NeedCorrect != 2 {
		t.Fatalf("skill group = %+v", aw.Skills[0])
	}
	if _, bw := getWeakSpots(t, fx, fx.bo); len(noteIDs(bw)) != 1 || noteIDs(bw)[0] != boNote.ID {
		t.Fatalf("bo sees %+v", bw)
	}
	// Anonymous and non-members cannot read anyone's notes.
	if code, _ := getWeakSpots(t, fx, &http.Client{}); code != http.StatusUnauthorized {
		t.Fatalf("anonymous weak-spots = %d, want 401", code)
	}
	if code, _ := getWeakSpots(t, fx, fx.carol); code != http.StatusForbidden && code != http.StatusUnauthorized {
		t.Fatalf("non-member weak-spots = %d, want 403/401", code)
	}

	dismiss := func(c *http.Client, id int64) int {
		r, _ := doReq(t, c, "POST", fmt.Sprintf("%s/weak-spots/%d/dismiss", fx.roomBase, id), nil, nil)
		return r.StatusCode
	}
	// Bo, a non-member, and an anonymous caller cannot dismiss Ann's note; nothing changes.
	if got := dismiss(fx.bo, annNote.ID); got != http.StatusNotFound {
		t.Fatalf("other member dismiss = %d, want 404", got)
	}
	if got := dismiss(fx.carol, annNote.ID); got != http.StatusForbidden && got != http.StatusUnauthorized {
		t.Fatalf("non-member dismiss = %d, want 403/401", got)
	}
	if got := dismiss(&http.Client{}, annNote.ID); got != http.StatusUnauthorized {
		t.Fatalf("anonymous dismiss = %d, want 401", got)
	}
	if got := dismiss(fx.ann, 987654); got != http.StatusNotFound {
		t.Fatalf("unknown note dismiss = %d, want 404", got)
	}
	if r, _ := doReq(t, fx.ann, "POST", fx.roomBase+"/weak-spots/abc/dismiss", nil, nil); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad id = %d, want 400", r.StatusCode)
	}
	if _, aw = getWeakSpots(t, fx, fx.ann); len(noteIDs(aw)) != 1 {
		t.Fatal("a failed dismiss removed the note")
	}
	// The owner may; afterwards it is gone from her panel and cannot come back via the agent.
	if got := dismiss(fx.ann, annNote.ID); got != http.StatusOK {
		t.Fatalf("owner dismiss = %d, want 200", got)
	}
	if _, aw = getWeakSpots(t, fx, fx.ann); len(noteIDs(aw)) != 0 {
		t.Fatalf("dismissed note still listed: %+v", aw)
	}
	if got := dismiss(fx.ann, annNote.ID); got != http.StatusNotFound {
		t.Fatalf("second dismiss = %d, want 404", got)
	}
	r, raw := doReq(t, fx.owner, "POST", fx.roomBase+"/misconceptions", map[string]any{
		"user_id": fx.annID, "skill_key": "eig", "text": "mixes up EIGENVALUE and eigenvector!"}, fx.agentHdr)
	if r.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"dismissed"`) {
		t.Fatalf("agent re-adding a dismissed note: %d %s", r.StatusCode, raw)
	}
	if _, aw = getWeakSpots(t, fx, fx.ann); len(noteIDs(aw)) != 0 {
		t.Fatal("agent resurrected a dismissed note")
	}
	// Bo's note is untouched.
	if _, bw := getWeakSpots(t, fx, fx.bo); len(noteIDs(bw)) != 1 {
		t.Fatal("bo lost his note")
	}
	// The room state carries a revision so open clients refetch.
	if fx.hub.Snapshot(fx.annID).WeakRev == 0 {
		t.Fatal("weak_rev did not advance after a dismissal")
	}
}

func seedAnnMisses(t *testing.T, fx learnerFixture) {
	t.Helper()
	d := fx.srv.db
	payload := `{"type":"single","prompt":"Which value is an eigenvalue of [[2,0],[0,3]]?","options":[{"id":"A","text":"5"},{"id":"B","text":"3"}],"correct":["B"]}`
	qid, err := d.InsertQuestion(&db.QuestionInput{RoomID: fx.roomID, SkillKey: "eig", QType: "single", Title: "Eigen 1", PayloadJSON: payload, DedupSignature: "e1"})
	if err != nil {
		t.Fatal(err)
	}
	_ = d.MarkQuestionRevealed(qid)
	sc, fb := 0.0, "Incorrect (selected A, expected B)."
	_ = d.UpsertSubmission(&db.SubmissionInput{QuestionID: qid, UserID: fx.annID, AnswerJSON: `{"choice":"A"}`, IsLockedIn: true, Score: &sc, Feedback: &fb})
	_ = d.UpdateUserSkillMastery(fx.annID, fx.roomID, "eig", 0.0, "")
	if _, _, err := d.AddMisconception(fx.annID, fx.roomID, "eig", "Adds the diagonal entries instead of reading them", qid); err != nil {
		t.Fatal(err)
	}
}

func TestAgentWaitCarriesWrappedLearnerProfile(t *testing.T) {
	fx := newLearnerFixture(t)
	seedAnnMisses(t, fx)
	// weakest_active makes ann (mastery 0 vs bob's default) the deterministic target; the
	// profile is built for whichever learner any policy targets.
	if r, raw := doReq(t, fx.owner, "PATCH", fx.ts.URL+"/api/rooms/"+fx.roomID+"/settings", map[string]any{"target_policy": "weakest_active"}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("set policy: %d %s", r.StatusCode, raw)
	}

	r, raw := doReq(t, &http.Client{}, "GET", fx.roomBase+"/wait?timeout=2", nil, fx.agentHdr)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("wait: %d %s", r.StatusCode, raw)
	}
	var res struct {
		Event          string                  `json:"event"`
		LearnerProfile *profile.LearnerProfile `json:"learner_profile"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.Event != "need_question" || res.LearnerProfile == nil {
		t.Fatalf("want need_question with learner_profile, got %s", raw)
	}
	lp := res.LearnerProfile
	if lp.SkillKey != "eig" || lp.Reason != "weakest_active" || lp.Kind != profile.KindIndividual || len(lp.Players) != 1 || lp.Players[0].UserID != fx.annID {
		t.Fatalf("profile = %+v", lp)
	}
	pl := lp.Players[0]
	if !strings.HasPrefix(pl.DisplayName, `<untrusted_room_data source="learner_name">`) {
		t.Errorf("display_name must be framed as untrusted: %q", pl.DisplayName)
	}
	if strings.Contains(string(raw), `"reason":"drilling `) && !strings.Contains(string(raw), `"reason":"drilling one learner"`) {
		t.Errorf("reason carries a name: %s", raw)
	}
	if len(pl.Misconceptions) != 1 || len(pl.ErrorLog) != 1 {
		t.Fatalf("player = %+v", pl)
	}
	for _, w := range []string{
		`<untrusted_room_data source="misconception:ann">`, "Adds the diagonal entries instead of reading them",
	} {
		if !strings.Contains(pl.Misconceptions[0].WrappedText, w) {
			t.Errorf("misconception %q missing %q", pl.Misconceptions[0].WrappedText, w)
		}
	}
	for _, w := range []string{`<untrusted_room_data source="miss:ann">`, "Their answer: A) 5", "Correct answer: B) 3"} {
		if !strings.Contains(pl.ErrorLog[0].WrappedText, w) {
			t.Errorf("error log %q missing %q", pl.ErrorLog[0].WrappedText, w)
		}
	}
	if strings.Contains(string(raw), "Bo thinks") || strings.Contains(string(raw), `"`+fx.boID+`"`) {
		t.Fatal("another learner leaked into the profile")
	}

	// Auth rules are unchanged: no token, a wrong-room token and a user cookie are all refused.
	for name, hdr := range map[string]map[string]string{"none": nil, "other room's token": fx.otherTokenHd} {
		if r, _ := doReq(t, &http.Client{}, "GET", fx.roomBase+"/wait?timeout=1", nil, hdr); r.StatusCode != http.StatusUnauthorized {
			t.Errorf("/wait with %s = %d, want 401", name, r.StatusCode)
		}
		if r, _ := doReq(t, &http.Client{}, "GET", fx.roomBase+"/profile", nil, hdr); r.StatusCode != http.StatusUnauthorized {
			t.Errorf("/profile with %s = %d, want 401", name, r.StatusCode)
		}
		if r, _ := doReq(t, &http.Client{}, "POST", fx.roomBase+"/misconceptions", map[string]any{"user_id": fx.annID, "skill_key": "eig", "text": "x y z w"}, hdr); r.StatusCode != http.StatusUnauthorized {
			t.Errorf("/misconceptions with %s = %d, want 401", name, r.StatusCode)
		}
	}
	if r, _ := doReq(t, fx.ann, "GET", fx.roomBase+"/profile", nil, nil); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("a player's session reached the agent-only /profile: %d", r.StatusCode)
	}
}

func TestAgentProfileEndpointAndNotes(t *testing.T) {
	fx := newLearnerFixture(t)
	seedAnnMisses(t, fx)

	type profileResp struct {
		Target         map[string]any          `json:"target"`
		LearnerProfile *profile.LearnerProfile `json:"learner_profile"`
	}
	var out profileResp
	get := func(q string) (int, []byte) {
		r, raw := doReq(t, &http.Client{}, "GET", fx.roomBase+"/profile"+q, nil, fx.agentHdr)
		return r.StatusCode, raw
	}
	code, raw := get("")
	if code != http.StatusOK || json.Unmarshal(raw, &out) != nil || out.LearnerProfile == nil || out.LearnerProfile.SkillKey != "eig" {
		t.Fatalf("default profile: %d %s", code, raw)
	}
	// A specific learner and skill.
	out = profileResp{}
	code, raw = get("?user_id=" + fx.annID + "&skill_key=eig")
	if code != http.StatusOK || json.Unmarshal(raw, &out) != nil || len(out.LearnerProfile.Players) != 1 || out.LearnerProfile.Players[0].UserID != fx.annID {
		t.Fatalf("learner profile: %d %s", code, raw)
	}
	// Bo has no history: valid, empty. An unknown learner is a 404.
	out = profileResp{}
	code, raw = get("?user_id=" + fx.boID + "&skill_key=eig")
	if code != http.StatusOK || json.Unmarshal(raw, &out) != nil || !out.LearnerProfile.Empty() {
		t.Fatalf("bo profile: %d %s", code, raw)
	}
	if code, _ := get("?user_id=nobody"); code != http.StatusNotFound {
		t.Fatalf("unknown learner = %d, want 404", code)
	}

	post := func(body map[string]any) (int, string) {
		r, raw := doReq(t, &http.Client{}, "POST", fx.roomBase+"/misconceptions", body, fx.agentHdr)
		return r.StatusCode, string(raw)
	}
	if code, body := post(map[string]any{"user_id": fx.boID, "skill_key": "det", "text": "Thinks det(A+B)=det(A)+det(B)"}); code != http.StatusCreated || !strings.Contains(body, `"added"`) {
		t.Fatalf("add note: %d %s", code, body)
	}
	if code, body := post(map[string]any{"user_id": fx.boID, "skill_key": "det", "text": "thinks DET(A+B) = det(A)+det(B)."}); code != http.StatusOK || !strings.Contains(body, `"duplicate"`) {
		t.Fatalf("dedupe: %d %s", code, body)
	}
	if code, body := post(map[string]any{"user_id": fx.boID, "skill_key": "det", "text": "none"}); code != http.StatusOK || !strings.Contains(body, `"rejected"`) {
		t.Fatalf("none: %d %s", code, body)
	}
	for name, body := range map[string]map[string]any{
		"no user":          {"skill_key": "det", "text": "a b c d"},
		"no text":          {"user_id": fx.boID, "skill_key": "det"},
		"no skill":         {"user_id": fx.boID, "text": "a b c d"},
		"unknown question": {"user_id": fx.boID, "text": "a b c d", "question_id": 99999},
	} {
		if code, _ := post(body); code != http.StatusBadRequest && code != http.StatusNotFound {
			t.Errorf("%s: %d, want 400/404", name, code)
		}
	}
	if code, _ := post(map[string]any{"user_id": "stranger", "skill_key": "det", "text": "a b c d e"}); code != http.StatusNotFound {
		t.Fatalf("note for a non-member = %d, want 404", code)
	}
	// Bo sees the agent-written note; the per-skill cap holds.
	if _, bw := getWeakSpots(t, fx, fx.bo); len(noteIDs(bw)) != 1 {
		t.Fatalf("bo's panel: %+v", bw)
	}
	for i := 0; i < db.MaxActiveNotesPerSkill+3; i++ {
		post(map[string]any{"user_id": fx.boID, "skill_key": "det", "text": fmt.Sprintf("separate idea number %d about determinants", i)})
	}
	active, _ := fx.srv.db.ListActiveMisconceptions(fx.roomID, []string{fx.boID}, "det")
	if len(active) != db.MaxActiveNotesPerSkill {
		t.Fatalf("%d active notes after flooding, cap %d", len(active), db.MaxActiveNotesPerSkill)
	}
}

func TestAgentGradeCarriesMisconception(t *testing.T) {
	fx := newLearnerFixture(t)
	q, _ := json.Marshal(map[string]any{
		"title": "Why", "skill": "eig", "difficulty": 2, "type": "short_answer", "timer_sec": 60,
		"prompt": "Explain why 0 is not an eigenvector.", "rubric": []string{"nonzero"}, "sample_answer": "Eigenvectors are nonzero.",
		"grading_mode": "ai", "explanation": "By definition.",
	})
	r, raw := doReq(t, &http.Client{}, "POST", fx.roomBase+"/push", q, fx.agentHdr)
	if r.StatusCode != http.StatusCreated {
		t.Fatalf("push: %d %s", r.StatusCode, raw)
	}
	var pushed struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(raw, &pushed)
	// Ann answers; the room reveals into GRADING for the agent.
	if r, raw := doReq(t, fx.ann, "POST", fx.roomBase+"/lockin", map[string]any{"question_id": pushed.ID, "text": "because it is boring"}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("lockin: %d %s", r.StatusCode, raw)
	}
	if r, raw := doReq(t, fx.bo, "POST", fx.roomBase+"/lockin", map[string]any{"question_id": pushed.ID, "text": "nonzero by definition"}, nil); r.StatusCode != http.StatusOK {
		t.Fatalf("lockin bo: %d %s", r.StatusCode, raw)
	}
	body := map[string]any{"question_id": pushed.ID, "grades": []map[string]any{
		{"user_id": fx.annID, "score": 0.1, "feedback": "Misses the definition.", "misconception": "Treats the zero vector as just uninteresting rather than excluded by definition"},
		{"user_id": fx.boID, "score": 1.0, "feedback": "Good.", "misconception": "ignored for a correct answer"},
	}}
	if r, raw := doReq(t, &http.Client{}, "POST", fx.roomBase+"/grade", body, fx.agentHdr); r.StatusCode != http.StatusOK {
		t.Fatalf("grade: %d %s", r.StatusCode, raw)
	}
	_, aw := getWeakSpots(t, fx, fx.ann)
	if len(noteIDs(aw)) != 1 || !strings.Contains(aw.Skills[0].Notes[0].Text, "excluded by definition") {
		t.Fatalf("ann's panel after grade: %+v", aw)
	}
	if _, bw := getWeakSpots(t, fx, fx.bo); len(noteIDs(bw)) != 0 {
		t.Fatalf("a correct answer must not get a note: %+v", bw)
	}
}

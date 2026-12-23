package room

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/amuhak/lockin/internal/db"
)

func TestQuestionCarriesTheTopicsName(t *testing.T) {
	database, h := openTestHub(t, Config{})
	if err := database.UpsertRoomSkillsMergeOnly("default", []db.RoomSkillRow{{RoomID: "default", SkillKey: "one_way_anova", DisplayName: "One-Way ANOVA"}}); err != nil {
		t.Fatal(err)
	}
	ann, _ := h.Join("Ann")
	res, err := h.PushQuestion([]byte(`{"title":"T","skill":"one_way_anova","difficulty":3,"type":"numeric","timer_sec":60,"prompt":"What is 40+2?","explanation":"Add.","answer":{"value":42,"expr":"40+2","tolerance":0.1}}`))
	if err != nil {
		t.Fatal(err)
	}
	shown := func(v any) bool {
		b, _ := json.Marshal(v)
		return strings.Contains(string(b), `"skill_display":"One-Way ANOVA"`)
	}
	if !shown(h.Snapshot(ann.ID)) {
		t.Error("live question lacks the name")
	}
	if err := h.LockIn(ann.ID, AnswerInput{QuestionID: res.ID, Value: "42"}); err != nil {
		t.Fatal(err)
	}
	if s := h.Snapshot(ann.ID); s.State != StateRevealed || !shown(s) {
		t.Errorf("revealed question (%s) lacks the name", s.State)
	}
	if d, err := h.GetHistoryDetail(ann.ID, res.ID); err != nil || !shown(d) {
		t.Errorf("history lacks the name (err %v)", err)
	}
}

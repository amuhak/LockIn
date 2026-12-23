package room

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/amuhak/lockin/internal/db"
	"github.com/amuhak/lockin/internal/question"
)

// CancelQuestion voids a revealed question for everyone because its answer key is wrong: no score,
// no weak spot, no replay. why is shown in the question's thread. Cancelling twice does nothing.
func (h *Hub) CancelQuestion(qID int64, why, approvedBy string) error {
	return h.cancelQuestion(qID, false, "The answer key was wrong", why, approvedBy)
}

// ContestQuestion voids a revealed question like CancelQuestion, for a key the reviewers disagree
// about: nobody should win or lose points on it.
func (h *Hub) ContestQuestion(qID int64, why, approvedBy string) error {
	return h.cancelQuestion(qID, true, "The tutor and the independent check disagree about the answer key", why, approvedBy)
}

func (h *Hub) cancelQuestion(qID int64, contested bool, cause, why, approvedBy string) error {
	h.mu.Lock()
	row, err := h.db.GetQuestion(qID)
	if err != nil || row.RoomID != h.cfg.RoomID {
		h.mu.Unlock()
		return ErrNotFound
	}
	if row.Status != "revealed" {
		h.mu.Unlock()
		return ErrInvalidState
	}
	if payloadCancelled(row.PayloadJSON) {
		h.mu.Unlock()
		return nil
	}
	users, err := h.db.CancelQuestion(h.cfg.RoomID, qID, contested, "Cancelled: "+why, approvedBy)
	if err != nil {
		h.mu.Unlock()
		return err
	}
	if h.currentRow != nil {
		if cur, err := h.db.GetQuestion(h.currentRow.ID); err == nil && payloadCancelled(cur.PayloadJSON) {
			var pay question.QuestionPayload
			if json.Unmarshal([]byte(cur.PayloadJSON), &pay) == nil {
				h.currentRow, h.currentPay = cur, &pay
			}
		}
	}
	if len(users) > 0 {
		h.bumpNotesRevLocked(users...)
	}
	msgs := h.systemNoteLocked(qID, "**Question cancelled for everyone.** "+cause+", so it no longer counts towards scores, weak spots or reviews. "+why)
	h.notifyWaitersLocked() // the buffer may have lost a queued replay
	h.mu.Unlock()
	deliverSSE(msgs)
	return nil
}

// PostSystemNote adds a system message to a question's thread.
func (h *Hub) PostSystemNote(qID int64, content string) {
	h.mu.Lock()
	msgs := h.systemNoteLocked(qID, content)
	h.mu.Unlock()
	deliverSSE(msgs)
}

func (h *Hub) systemNoteLocked(qID int64, content string) []sseDispatch {
	_, _ = h.db.InsertClarifyMessage(&db.ClarifyInput{
		QuestionID: qID,
		SenderType: "system",
		SenderName: "SYSTEM",
		Content:    strings.TrimSpace(content),
	})
	h.dbCacheValid = false
	list, _ := h.db.ListClarifyMessages(qID)
	payload, _ := json.Marshal(map[string]any{
		"question_id": qID,
		"messages":    list,
		"streaming":   h.currentRow != nil && h.currentRow.ID == qID && h.clarifyBusyLocked(),
	})
	var out []sseDispatch
	for client := range h.sseSubs {
		out = append(out, sseDispatch{client: client, msg: SSEMessage{Event: "clarify", Data: payload}})
	}
	return append(out, h.buildPerClientStateLocked()...)
}

// RevealedQuestion returns the payload of a revealed question of this room.
func (h *Hub) RevealedQuestion(qID int64) (*question.QuestionPayload, error) {
	row, err := h.db.GetQuestion(qID)
	if err != nil || row.RoomID != h.cfg.RoomID || row.Status != "revealed" {
		return nil, ErrNotFound
	}
	var pay question.QuestionPayload
	if err := json.Unmarshal([]byte(row.PayloadJSON), &pay); err != nil {
		return nil, fmt.Errorf("room.RevealedQuestion: %w", err)
	}
	return &pay, nil
}

func payloadCancelled(payloadJSON string) bool {
	if !strings.Contains(payloadJSON, `"cancelled"`) {
		return false
	}
	var p struct {
		Cancelled bool `json:"cancelled"`
	}
	return json.Unmarshal([]byte(payloadJSON), &p) == nil && p.Cancelled
}

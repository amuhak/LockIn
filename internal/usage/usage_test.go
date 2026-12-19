package usage

import (
	"context"
	"encoding/json"
	"testing"
)

func TestWithMergesNonEmptyFields(t *testing.T) {
	ctx := With(context.Background(), Tag{UserID: "u1"})
	ctx = With(ctx, Tag{RoomID: "r1", Purpose: PurposeClarify})
	if got := From(ctx); got != (Tag{RoomID: "r1", UserID: "u1", Purpose: PurposeClarify}) {
		t.Fatalf("tag = %+v", got)
	}
	ctx = With(ctx, Tag{Purpose: PurposeVerify}) // overrides only what it sets
	if got := From(ctx); got != (Tag{RoomID: "r1", UserID: "u1", Purpose: PurposeVerify}) {
		t.Fatalf("tag = %+v", got)
	}
	if got := From(context.Background()); got != (Tag{}) {
		t.Fatalf("untagged ctx = %+v", got)
	}
}

func TestParseIsLenient(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want Usage
	}{
		{`{"prompt_tokens":12,"completion_tokens":3,"total_tokens":15}`, Usage{12, 3}},
		{`{"prompt_tokens":12.0}`, Usage{12, 0}},
		{`{"prompt_tokens":-5,"completion_tokens":null}`, Usage{0, 0}},
		{`{"prompt_tokens":"12"}`, Usage{}},
		{`"n/a"`, Usage{}},
		{`null`, Usage{}},
		{``, Usage{}},
		{`{"prompt_tokens":1e30}`, Usage{PromptTokens: 1 << 31}},
	} {
		if got := Parse(json.RawMessage(tc.raw)); got != tc.want {
			t.Errorf("Parse(%s) = %+v, want %+v", tc.raw, got, tc.want)
		}
	}
}

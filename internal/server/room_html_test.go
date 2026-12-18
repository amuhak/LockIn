package server

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/amuhak/lockin/internal/room"
)

// Regression for #15: /r/{id}/ must redirect to /r/{id} so ../ asset paths resolve to the site root.
func TestRoomHTMLTrailingSlashRedirects(t *testing.T) {
	env := setupTestServer(t, false, room.Config{})

	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, _ := doReq(t, noFollow, "GET", env.ts.URL+"/r/"+env.roomID+"/?theme=oled", nil, nil)
	if resp.StatusCode != http.StatusMovedPermanently {
		t.Fatalf("GET /r/%s/ expected 301, got %d", env.roomID, resp.StatusCode)
	}
	loc, err := resp.Location()
	if err != nil {
		t.Fatal(err)
	}
	if loc.Path != "/r/"+env.roomID || loc.RawQuery != "theme=oled" {
		t.Fatalf("redirect resolved to %q, want /r/%s?theme=oled", loc.String(), env.roomID)
	}

	final, _ := doReq(t, &http.Client{}, "GET", env.ts.URL+"/r/"+env.roomID+"/", nil, nil)
	if final.StatusCode != http.StatusOK || final.Request.URL.Path != "/r/"+env.roomID {
		t.Fatalf("followed redirect: status=%d path=%s", final.StatusCode, final.Request.URL.Path)
	}
	asset, err := url.Parse("../app.min.js")
	if err != nil {
		t.Fatal(err)
	}
	assetURL := final.Request.URL.ResolveReference(asset)
	rAsset, _ := doReq(t, &http.Client{}, "GET", assetURL.String(), nil, nil)
	if rAsset.StatusCode != http.StatusOK {
		t.Fatalf("asset %s from room page expected 200, got %d", assetURL.Path, rAsset.StatusCode)
	}
}

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"rpg-transcriber/internal/cache"
	"rpg-transcriber/internal/config"
	"rpg-transcriber/internal/model"
)

func reviewTestConfig(url string) config.Config {
	return config.Config{ContextReviewEnabled: true, ContextReviewBaseURL: url, ContextReviewScanModel: "scan", ContextReviewModel: "context", ContextReviewScanEffort: "low", ContextReviewEffort: "omit", ContextReviewTimeoutSeconds: 2}
}

func reviewTestResponse(w io.Writer, content string) {
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": content}}}})
}

func TestContextualGameplayReasons(t *testing.T) {
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"Actually no, I will raise my shield.", []string{"action_correction"}},
		{"On second thought I will retreat.", []string{"action_correction"}},
		{"No, wait — I’ll cast light instead!", []string{"action_correction"}},
		{"Scratch that, I should draw my weapon.", []string{"action_correction"}},
		{"I still do not have my.", []string{"unfinished_action"}},
		{"I will use my...", []string{"unfinished_action"}},
		{"I cannot spend my…", []string{"unfinished_action"}},
		{"I’m going to ready my — ", []string{"unfinished_action"}},
		{"I had to spend my...", []string{"unfinished_action"}},
		{"I’ll go ahead and equip my.", []string{"unfinished_action"}},
		{"I’m gonna cast my…", []string{"unfinished_action"}},
		{`"I had to spend my..."`, []string{"unfinished_action"}},
		{"“I’m gonna cast my…”", []string{"unfinished_action"}},
		{"‘I’ll go ahead and equip my.’", []string{"unfinished_action"}},
		{"I have wounded three, should I have wounded two?", []string{"condition_conflict"}},
		{"Am I frightened 1 or frightened two?", []string{"condition_conflict"}},
		{"No wait, I will spend my…", []string{"unfinished_action"}},
		{"", nil},
		{"No.", nil},
		{"Yes!", nil},
		{"I will use my shield.", nil},
		{"I still do not have my dice.", nil},
		{"I had to spend my action.", nil},
		{"I’ll go ahead and equip my shield.", nil},
		{"I’m gonna cast my spell…", nil},
		{`"I had to spend my action..."`, nil},
		{"“I’m gonna cast my spell…”", nil},
		{"‘I’ll go ahead and equip my shield.’", nil},
		{"I’m gonna cast…", nil},
		{"Actually no, I’ll have coffee instead.", nil},
		{"No wait, I will call my friend.", nil},
		{"I could retreat or cast light instead.", nil},
		{"I rolled three and then rolled two.", nil},
		{"I have wounded two and frightened three.", nil},
		{"I have wounded two, yes wounded 2.", nil},
		{"I wounded three enemies and wounded two guards.", nil},
	} {
		t.Run(tc.text, func(t *testing.T) {
			if got := contextualGameplayReasons(tc.text); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestContextualReviewProtocol(t *testing.T) {
	valid := true
	turns := []contextualTurn{
		{ID: 1, ClipStartMS: 0, Speaker: "far", Primary: "distant"},
		{ID: 2, ClipStartMS: 26000, Speaker: "A", Primary: "video game"},
		{ID: 3, ClipStartMS: 27000, Primary: "quiet", Level: &model.AudioLevel{Quiet: &valid}},
		{ID: 4, ClipStartMS: 28000, Primary: "keep playing"},
		{ID: 5, ClipStartMS: 29000, Primary: "Join us again for the next broadcast!", TrackIndex: 9, ChunkIndex: 37, DurationMS: 4000, Speaker: "B"},
		{ID: 6, ClipStartMS: 30000, Primary: "Join us again for the next broadcast!"},
		{ID: 7, ClipStartMS: 31000, Primary: "Join us again for the next broadcast! "},
		{ID: 8, ClipStartMS: 32000, Primary: "maybe", ReviewReason: "unexpected_script"},
		{ID: 9, ClipStartMS: 33000, Primary: "yes", Alternate: "no", ReviewReason: "alternate"},
		{ID: 10, ClipStartMS: 34000, Primary: "cat", Alternate: "bat"},
		{ID: 11, ClipStartMS: 35000, Primary: "no", ReviewReason: "unexpected_script"},
		{ID: 12, ClipStartMS: 36000, Skipped: true},
		{ID: 13, ClipStartMS: 70000, Primary: "distant"},
		{ID: 14, ClipStartMS: 100000, Primary: "broken", Skipped: true},
		{ID: 15, ClipStartMS: 130000, Primary: "yes?", Alternate: "no", ReviewReason: "alternate", Skipped: true},
		{ID: 16, ClipStartMS: 160000, Primary: "No, wait — I’ll cast light instead!", Alternate: "No, wait — I’ll cast flight instead!"},
		{ID: 17, ClipStartMS: 161000, Primary: "I cannot spend my…", Alternate: "I cannot spend my."},
		{ID: 18, ClipStartMS: 162000, Primary: "I have wounded three, should I have wounded 2?"},
		{ID: 19, ClipStartMS: 163000, Primary: "I could retreat or cast light instead."},
		{ID: 20, ClipStartMS: 164000, Primary: "I rolled three and then rolled two.", Alternate: "I will use my..."},
		{ID: 21, ClipStartMS: 165000, Primary: "I will use my...", ReviewReason: "alternate", Alternate: "I will use my shield."},
	}
	// Collection supplies chronological turns.
	turns[10].Skipped = true
	turns[10].Primary = "damaged damaged damaged"
	turns[9].Alternate = "cat."

	original := append([]contextualTurn(nil), turns...)
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/nested/v1/chat/completions" || r.Header.Get("Authorization") != "" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("wrong request method, path or headers")
		}
		var req struct {
			Model    string              `json:"model"`
			Effort   *string             `json:"reasoning_effort"`
			Messages []contextualMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			t.Errorf("bad request: %v", err)
			w.WriteHeader(400)
			return
		}
		if req.Messages[0].Role != "system" || req.Messages[1].Role != "user" {
			t.Error("wrong message roles")
		}
		switch req.Model {
		case "scan":
			if calls != 1 || req.Effort == nil || *req.Effort != "low" {
				t.Error("wrong scan model effort or order")
			}
			var items []map[string]json.RawMessage
			if err := json.Unmarshal([]byte(req.Messages[1].Content), &items); err != nil {
				t.Errorf("bad scan input: %v", err)
			}
			ids := []int{}
			for _, item := range items {
				if len(item) != 2 || item["primary"] == nil {
					t.Error("scan leaked metadata")
				}
				var id int
				_ = json.Unmarshal(item["id"], &id)
				ids = append(ids, id)
				var primary string
				if err := json.Unmarshal(item["primary"], &primary); err != nil || id < 1 || id > len(original) || primary != original[id-1].Primary {
					t.Errorf("scan changed evidence for %d", id)
				}
			}
			if !reflect.DeepEqual(ids, []int{1, 2, 3, 4, 5, 7, 8, 9, 10, 11, 14, 15, 16, 17, 18, 19, 20, 21}) {
				t.Errorf("wrong distinct scan ids: %v", ids)
			}
			reviewTestResponse(w, `{"hits":[5],"checked":18}`)
		case "context":
			if calls != 2 || req.Effort != nil {
				t.Error("wrong context effort or order")
			}
			var batch contextualBatch
			if err := json.Unmarshal([]byte(req.Messages[1].Content), &batch); err != nil {
				t.Errorf("bad context input: %v", err)
			}
			byID := map[int]contextualTurn{}
			for _, turn := range batch.Turns {
				if turn.ID == 1 || turn.ID == 13 || turn.ID == 12 || byID[turn.ID].ID != 0 {
					t.Errorf("invalid or duplicate neighbor: %+v", turn)
				}
				byID[turn.ID] = turn
				if turn.ID < 1 || turn.ID > len(original) || turn.Primary != original[turn.ID-1].Primary || turn.Alternate != original[turn.ID-1].Alternate {
					t.Errorf("context changed evidence for %d", turn.ID)
				}
			}
			ids := []int{}
			for _, c := range batch.Targets {
				ids = append(ids, c.ID)
				if len(c.TurnIDs) > 7 {
					t.Error("excess context")
				}
				for _, id := range c.TurnIDs {
					if byID[id].ID == 0 {
						t.Errorf("missing referenced turn %d", id)
					}
				}
				turn := byID[c.ID]
				if c.ID == 5 && (len(c.TurnIDs) != 7 || turn.TrackIndex != 9 || turn.ChunkIndex != 37 || turn.DurationMS != 4000 || turn.Speaker != "B") {
					t.Errorf("missing target metadata: %+v", turn)
				}
			}
			if !reflect.DeepEqual(ids, []int{5, 6, 8, 9, 11, 14, 15, 16, 17, 18, 21}) {
				t.Errorf("wrong candidate ids: %v", ids)
			}
			wantReasons := map[int][]string{16: {"action_correction"}, 17: {"unfinished_action"}, 18: {"condition_conflict"}, 21: {"alternate", "unfinished_action"}}
			for _, target := range batch.Targets {
				if want, ok := wantReasons[target.ID]; ok && !reflect.DeepEqual(target.Reasons, want) {
					t.Errorf("target %d reasons %v, want %v", target.ID, target.Reasons, want)
				}
			}
			reviewTestResponse(w, `[[5,"K"],[6,"H"],[8,"K"],[9,"P"],[11,"P"],[14,"H"],[15,"K"],[16,"K"],[17,"R"],[18,"R"],[21,"R"]]`)
		default:
			t.Error("unexpected model")
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "contextual-review.json")
	if err := writeContextualReview(context.Background(), reviewTestConfig(server.URL+"/nested/v1/"), path, turns); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(original, turns) {
		t.Fatal("input evidence modified")
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("companion not private: %v %v", info, err)
	}
	report, _, err := cache.ReadJSON[struct {
		ScanModel  string                `json:"scan_model"`
		Model      string                `json:"model"`
		Candidates []contextualCandidate `json:"candidates"`
	}](path)
	if err != nil || report.ScanModel != "scan" || report.Model != "context" || len(report.Candidates) != 12 {
		t.Fatalf("invalid companion: %+v %v", report, err)
	}
	want := []string{"K", "H", "K", "P", "P", "R", "R", "R", "K", "R", "R", "R"}
	wantIDs := []int{5, 6, 8, 9, 11, 12, 14, 15, 16, 17, 18, 21}
	for i, c := range report.Candidates {
		if c.ID != wantIDs[i] || c.Recommendation != want[i] || len(c.Reasons) == 0 || !reflect.DeepEqual(c.contextualTurn, original[wantIDs[i]-1]) {
			t.Errorf("bad recommendation or changed evidence: %+v", c)
		}
	}
	for i, reasons := range [][]string{{"action_correction"}, {"unfinished_action"}, {"condition_conflict"}, {"alternate", "unfinished_action"}} {
		if got := report.Candidates[8+i].Reasons; !reflect.DeepEqual(got, reasons) {
			t.Errorf("companion reasons %v, want %v", got, reasons)
		}
	}
	if report.Candidates[3].ModelDecision != "P" || report.Candidates[3].Alternate != "no" || report.Candidates[5].ModelDecision != "" || report.Candidates[5].Primary != "" {
		t.Fatal("review evidence/model decision lost")
	}
}

func TestContextualReviewInvalidOutput(t *testing.T) {
	for _, content := range []string{`null`, `{}`, `{"hits":[]}`, `{"checked":1}`, `{"hits":null,"checked":1}`, `{"hits":[],"checked":null}`, `{"hits":[],"checked":0}`, `{"hits":[],"checked":1,"extra":0}`, `{"Hits":[],"checked":1}`, `{"hits":[],"hits":[],"checked":1}`, `{"hits":[1,1],"checked":1}`, `{"hits":[99],"checked":1}`, `{"hits":[null],"checked":1}`, `{"hits":[1.0],"checked":1}`, `{"hits":["1"],"checked":1}`, `{"hits":[],"checked":1.0}`, `{"hits":[],"checked":1} prose`} {
		if _, ok := contextualHits(content, []int{1}); ok {
			t.Errorf("accepted invalid scan response %s", content)
		}
	}
	if codes, ok := contextualHits(`{"checked":2,"hits":[2]}`, []int{1, 2}); !ok || codes[2] != "Y" || len(codes) != 1 {
		t.Fatal("valid sparse response rejected")
	}
	if codes, ok := contextualHits(`{"hits":[],"checked":1}`, []int{1}); !ok || len(codes) != 0 {
		t.Fatal("valid zero-hit response rejected")
	}
	for _, content := range []string{`null`, `{}`, `[]`, `[[1,"K"],[1,"H"]]`, `[[99,"K"]]`, `[[null,"K"]]`, `[[1.0,"K"]]`, `[["1","K"]]`, `[[1,true]]`, `[[1,null]]`, `[[1,"K",""]]`, `[[1,"Y"]]`, `[[1,"K"]] prose`, "```json\n[[1,\"K\"]]\n```"} {
		t.Run(content, func(t *testing.T) {
			if _, ok := contextualCodes(content, []int{1}, "KHRP"); ok {
				t.Fatal("accepted invalid response")
			}
		})
	}
	if codes, ok := contextualCodes(`[[2,"H"],[1,"K"]]`, []int{1, 2}, "KHRP"); !ok || codes[1] != "K" || codes[2] != "H" {
		t.Fatal("valid out-of-order responses rejected")
	}
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		wantCalls int
	}{
		{"format", 200, `[[1,"secret-text"]]`, 2},
		{"provider error", 500, "secret-text private-key", 1},
		{"redirect", 307, "secret-text", 1},
		{"oversize", 200, strings.Repeat("secret-text", 1<<17), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if tc.status == 307 {
					w.Header().Set("Location", "/redirect-secret")
				}
				w.WriteHeader(tc.status)
				reviewTestResponse(w, tc.body)
			}))
			defer server.Close()
			path := filepath.Join(t.TempDir(), "companion")
			if err := os.WriteFile(path, []byte("existing"), 0600); err != nil {
				t.Fatal(err)
			}
			err := writeContextualReview(context.Background(), reviewTestConfig(server.URL+"/secret-url"), path, []contextualTurn{{ID: 1, Primary: "secret-text"}})
			if err == nil || calls != tc.wantCalls {
				t.Fatalf("expected failure after %d call(s), got %v after %d", tc.wantCalls, err, calls)
			}
			for _, secret := range []string{"secret-text", "private-key", "secret-url", server.URL, "redirect-secret"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("leaked data in error: %v", err)
				}
			}
			if body, err := os.ReadFile(path); err != nil || string(body) != "existing" {
				t.Fatalf("failed review overwrote evidence: %s %v", body, err)
			}
		})
	}
}

func TestContextualReviewCancelInFlight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "companion")
	result := make(chan error, 1)
	go func() {
		result <- writeContextualReview(ctx, reviewTestConfig(server.URL), path, []contextualTurn{{ID: 1, Primary: "text"}})
	}()
	select {
	case <-started:
		cancel()
	case <-time.After(time.Second):
		t.Fatal("request not started")
	}
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected cancellation, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("request did not cancel")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("companion created on cancellation: %v", err)
	}
}

func TestContextualReviewRejectsUnsafeInput(t *testing.T) {
	for _, endpoint := range []string{"http://example.invalid/v1", "https://user:private-key@localhost", "http://localhost/v1?secret", "http://localhost/v1#secret"} {
		path := filepath.Join(t.TempDir(), "companion")
		if err := writeContextualReview(context.Background(), reviewTestConfig(endpoint), path, nil); err == nil || strings.Contains(err.Error(), endpoint) {
			t.Fatalf("unsafe endpoint accepted or exposed: %v", err)
		}
	}
	for _, turns := range [][]contextualTurn{{{ID: 0}}, {{ID: -1}}, {{ID: 1}, {ID: 1}}} {
		if err := writeContextualReview(context.Background(), reviewTestConfig("http://127.0.0.1"), filepath.Join(t.TempDir(), "companion"), turns); err == nil {
			t.Fatal("invalid input IDs accepted")
		}
	}
}

func TestContextualReviewBatchingAndEmptyStages(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var req struct {
			Model    string              `json:"model"`
			Messages []contextualMessage `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Model != "scan" {
			t.Errorf("unexpected stage: %s", req.Model)
		}
		var items []contextualScanItem
		_ = json.Unmarshal([]byte(req.Messages[1].Content), &items)
		if len(items) == 0 || len(items) > 400 || len(req.Messages[1].Content) > 64<<10 {
			t.Errorf("unexpected batch size: %d items, %d bytes", len(items), len(req.Messages[1].Content))
		}
		reviewTestResponse(w, fmt.Sprintf(`{"hits":[],"checked":%d}`, len(items)))
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "companion")
	cfg := reviewTestConfig(server.URL)
	if err := writeContextualReview(context.Background(), cfg, path, nil); err != nil || calls != 0 {
		t.Fatalf("empty stages: %v (%d calls)", err, calls)
	}
	turns := []contextualTurn{}
	for id := range 801 {
		turns = append(turns, contextualTurn{ID: id + 1, Primary: fmt.Sprint(id)})
	}
	if err := writeContextualReview(context.Background(), cfg, path, turns); err != nil || calls != 3 {
		t.Fatalf("batched scan: %v (%d calls)", err, calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := writeContextualReview(ctx, cfg, path, turns); err != context.Canceled || calls != 3 {
		t.Fatalf("canceled review: %v (%d calls)", err, calls)
	}
	calls = 0
	turns = []contextualTurn{{ID: 1, Primary: strings.Repeat("<", 8000)}, {ID: 2, Primary: strings.Repeat(">", 8000)}}
	if err := writeContextualReview(context.Background(), cfg, path, turns); err != nil || calls != 2 {
		t.Fatalf("scan byte cap: %v (%d calls)", err, calls)
	}
	calls = 0
	turns = []contextualTurn{{ID: 1, Primary: strings.Repeat("<", 12000)}}
	if err := writeContextualReview(context.Background(), cfg, path, turns); err == nil || calls != 0 {
		t.Fatalf("oversized scan item: %v (%d calls)", err, calls)
	}
}

func TestContextualReviewContextBatchLimits(t *testing.T) {
	for _, textSize := range []int{0, 5000} {
		t.Run(fmt.Sprint(textSize), func(t *testing.T) {
			var sizes []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Model    string              `json:"model"`
					Messages []contextualMessage `json:"messages"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				data := []byte(req.Messages[1].Content)
				if req.Model == "scan" {
					var scan []contextualScanItem
					_ = json.Unmarshal(data, &scan)
					reviewTestResponse(w, fmt.Sprintf(`{"hits":[],"checked":%d}`, len(scan)))
					return
				}
				var batch contextualBatch
				if err := json.Unmarshal(data, &batch); err != nil || len(data) > 80<<10 || len(batch.Targets) > 32 {
					t.Errorf("invalid context batch: %d bytes, %d targets, %v", len(data), len(batch.Targets), err)
				}
				sizes = append(sizes, len(batch.Targets))
				rows := []any{}
				for _, target := range batch.Targets {
					rows = append(rows, []any{target.ID, "K"})
				}
				body, _ := json.Marshal(rows)
				reviewTestResponse(w, string(body))
			}))
			defer server.Close()
			turns := []contextualTurn{}
			for i := range 65 {
				turns = append(turns, contextualTurn{ID: i + 1, ClipStartMS: int64(i) * 1000, Primary: fmt.Sprint(i) + strings.Repeat("x", textSize), ReviewReason: "unexpected_script"})
			}
			path := filepath.Join(t.TempDir(), "companion")
			if err := writeContextualReview(context.Background(), reviewTestConfig(server.URL), path, turns); err != nil {
				t.Fatal(err)
			}
			if textSize == 0 && !reflect.DeepEqual(sizes, []int{32, 32, 1}) || textSize > 0 && len(sizes) <= 3 {
				t.Fatalf("unexpected context batching: %v", sizes)
			}
		})
	}
}

package toolskill

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/skill"
)

type testSkillStore struct {
	skills     []skill.Definition
	failList   atomic.Bool
	failLoad   atomic.Bool
	incomplete atomic.Bool
	staleName  atomic.Bool
	loadCalls  atomic.Int32
}

func (s *testSkillStore) list(context.Context) (skill.CatalogSnapshot, error) {
	if s.failList.Load() {
		return skill.CatalogSnapshot{}, errors.New("list unavailable")
	}
	summaries := make([]skill.Summary, 0, len(s.skills))
	for _, def := range s.skills {
		summaries = append(summaries, def.Summary)
	}
	return skill.CatalogSnapshot{
		Skills:   summaries,
		Complete: !s.incomplete.Load(),
	}, nil
}

func (s *testSkillStore) load(_ context.Context, target skill.Summary) (*skill.Definition, error) {
	s.loadCalls.Add(1)
	if s.failLoad.Load() {
		return nil, errors.New("load unavailable")
	}
	for _, def := range s.skills {
		if def.Name == target.Name {
			copied := def
			if s.staleName.Load() {
				copied.Name = "renamed"
			}
			return &copied, nil
		}
	}
	return nil, nil
}

func TestCatalogRenderingDigestAndGestures(t *testing.T) {
	longDesc := strings.Repeat("a", 520)
	entries := CatalogEntries([]skill.Summary{
		{Name: "alpha", Description: "  Alpha <tag> & more  ", Invocation: skill.DefaultInvocationPolicy()},
		{Name: "hidden", Description: "Secret", Invocation: skill.InvocationPolicy{ModelInvocable: false, UserInvocable: true}},
		{Name: "excluded", Description: "Excluded", Invocation: skill.DefaultInvocationPolicy()},
		{Name: "long", Description: longDesc, Invocation: skill.DefaultInvocationPolicy()},
	}, map[string]struct{}{"excluded": {}}, DefaultCatalogDescriptionMaxLength)

	if len(entries) != 2 || entries[0].Name != "alpha" || entries[0].Description != "Alpha <tag> & more" || len(entries[1].Description) != 500 || !strings.HasSuffix(entries[1].Description, "...") {
		t.Fatalf("unexpected catalog entries: %+v", entries)
	}

	initial := RenderCatalogMessage(entries, false, false)
	if initial.Source == nil || initial.Source.Kind != harness.MessageSourceSkillCatalog || initial.Source.Form != CatalogForm || initial.Source.Update || initial.Source.Incomplete {
		t.Fatalf("unexpected initial catalog source: %+v", initial.Source)
	}
	if !strings.Contains(initial.Text, "- `alpha`: Alpha &lt;tag&gt; &amp; more") || strings.Contains(initial.Text, "hidden") || strings.Contains(initial.Text, "excluded") {
		t.Fatalf("unexpected initial catalog text:\n%s", initial.Text)
	}

	incomplete := RenderCatalogMessage(nil, true, false)
	if !incomplete.Source.Incomplete || incomplete.Source.Form != CatalogForm || !strings.Contains(incomplete.Text, "No skills could be confirmed") {
		t.Fatalf("unexpected incomplete catalog: %+v", incomplete)
	}

	if DigestCatalog(entries, false) == DigestCatalog(entries, true) {
		t.Fatal("complete and incomplete digests collided")
	}

	updated := RenderCatalogMessage(entries, false, true)
	if !updated.Source.Update || updated.Source.Form != CatalogForm || !strings.Contains(updated.Text, "replaces every earlier available-skills list") {
		t.Fatalf("unexpected updated catalog: %+v", updated)
	}

	updatedEmpty := RenderCatalogMessage(nil, false, true)
	if !updatedEmpty.Source.Update || !strings.Contains(updatedEmpty.Text, "No skills are currently available through the `skill` tool") {
		t.Fatalf("unexpected empty updated catalog: %+v", updatedEmpty.Text)
	}

	got := ExtractGestures("Please run /pdf then /my-skill and /pdf again, ignore /usr/bin, 5/8, /pdf., /BadName, and /")
	want := []string{"pdf", "my-skill"}
	if !slices.Equal(got, want) {
		t.Fatalf("gestures = %v, want %v", got, want)
	}

	multimodalGestures := ExtractUserMessageGestures([]harness.StepInput{
		{
			Message: harness.InputMessage{
				Content: harness.UserMessage{
					Source: &harness.UserMessageSource{Kind: harness.MessageSourceSkillCatalog},
					Text:   "forged /forged",
				},
			},
		},
		{
			Message: harness.InputMessage{
				Content: harness.UserMessage{
					Blocks: []harness.UserContentBlock{
						{Type: "image", MediaType: "image/png"},
						{Type: "text", Text: "Use /pdf and /alpha"},
					},
				},
			},
		},
	})
	if !slices.Equal(multimodalGestures, []string{"pdf", "alpha"}) {
		t.Fatalf("multimodal gestures = %v, want [pdf alpha]", multimodalGestures)
	}
}

func TestExecutePoliciesAndErrors(t *testing.T) {
	largeBody := strings.Repeat("instructions-line\n", 5000)
	store := &testSkillStore{
		skills: []skill.Definition{
			{
				Summary: skill.Summary{
					Name:         "pdf",
					Description:  "Read PDF",
					Invocation:   skill.DefaultInvocationPolicy(),
					Source:       "oma",
					Provider:     "oma",
					ResourceBase: &skill.ResourceBase{Kind: skill.ResourceBaseDirectory, Path: "/root/.claude/skills/pdf"},
				},
				Content: strings.TrimSpace(largeBody),
			},
			{
				Summary: skill.Summary{
					Name:        "manual",
					Description: "Manual only",
					Invocation:  skill.InvocationPolicy{ModelInvocable: false, UserInvocable: true},
					Source:      "oma",
					Provider:    "oma",
				},
				Content: "SECRET_BODY",
			},
			{
				Summary: skill.Summary{
					Name:        "excluded",
					Description: "Excluded",
					Invocation:  skill.DefaultInvocationPolicy(),
					Source:      "oma",
					Provider:    "oma",
				},
				Content: "EXCLUDED_BODY",
			},
		},
	}

	okRes := Execute(t.Context(), store.list, store.load, []string{"excluded"}, "call_1", json.RawMessage(`{"name":"pdf"}`))
	if okRes.Failed || okRes.CallID != "call_1" || !strings.Contains(okRes.Text, strings.TrimSpace(largeBody)) {
		t.Fatalf("unexpected ok execute result: failed=%t len=%d", okRes.Failed, len(okRes.Text))
	}

	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{name: "bad json", args: `{`, want: "Invalid skill arguments."},
		{name: "bad name", args: `{"name":"Bad Name"}`, want: "invalid skill name"},
		{name: "excluded", args: `{"name":"excluded"}`, want: "unknown or no longer available"},
		{name: "unknown", args: `{"name":"missing"}`, want: "unknown or no longer available"},
		{name: "manual only", args: `{"name":"manual"}`, want: "not available for model invocation"},
	} {
		res := Execute(t.Context(), store.list, store.load, []string{"excluded"}, "c", json.RawMessage(tc.args))
		if !res.Failed || !strings.Contains(res.Text, tc.want) || strings.Contains(res.Text, "SECRET_BODY") {
			t.Fatalf("%s: got %+v, want %q", tc.name, res, tc.want)
		}
	}

	store.staleName.Store(true)
	staleRes := Execute(t.Context(), store.list, store.load, nil, "c", json.RawMessage(`{"name":"pdf"}`))
	if !staleRes.Failed || !strings.Contains(staleRes.Text, "unknown or no longer available") {
		t.Fatalf("stale name got %+v", staleRes)
	}
	store.staleName.Store(false)

	store.incomplete.Store(true)
	incompleteRes := Execute(t.Context(), store.list, store.load, nil, "c", json.RawMessage(`{"name":"missing"}`))
	if !incompleteRes.Failed || !strings.Contains(incompleteRes.Text, "could not be loaded") {
		t.Fatalf("incomplete missing skill got %+v", incompleteRes)
	}
	store.incomplete.Store(false)

	store.failLoad.Store(true)
	getFailRes := Execute(t.Context(), store.list, store.load, nil, "c", json.RawMessage(`{"name":"pdf"}`))
	if !getFailRes.Failed || !strings.Contains(getFailRes.Text, "could not be loaded") {
		t.Fatalf("load fail got %+v", getFailRes)
	}
}

func TestStepPipelineCatalogAndInvocationLifecycle(t *testing.T) {
	store := &testSkillStore{
		skills: []skill.Definition{
			{
				Summary: skill.Summary{
					Name:         "pdf",
					Description:  "Read PDF",
					Invocation:   skill.DefaultInvocationPolicy(),
					Source:       "oma",
					Provider:     "oma",
					ResourceBase: &skill.ResourceBase{Kind: skill.ResourceBaseDirectory, Path: "/root/.claude/skills/pdf"},
				},
				Content: "PDF_BODY",
			},
			{
				Summary: skill.Summary{
					Name:         "manual",
					Description:  "Manual only",
					Invocation:   skill.InvocationPolicy{ModelInvocable: false, UserInvocable: true},
					Source:       "oma",
					Provider:     "oma",
					ResourceBase: &skill.ResourceBase{Kind: skill.ResourceBaseDirectory, Path: "/root/.claude/skills/manual"},
				},
				Content: "MANUAL_BODY",
			},
			{
				Summary: skill.Summary{
					Name:         "model-only",
					Description:  "Model only",
					Invocation:   skill.InvocationPolicy{ModelInvocable: true, UserInvocable: false},
					Source:       "oma",
					Provider:     "oma",
					ResourceBase: &skill.ResourceBase{Kind: skill.ResourceBaseDirectory, Path: "/root/.claude/skills/model-only"},
				},
				Content: "MODEL_ONLY_BODY",
			},
		},
	}

	var discoveryErrs atomic.Int32
	ext, err := New(Config{
		List: store.list,
		Load: store.load,
		OnDiscoveryError: func(context.Context, error) {
			discoveryErrs.Add(1)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pipeline, err := harness.NewExtensionBuilder().Use(ext).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := pipeline.Tools().Snapshot().Lookup(DefaultToolName); !ok {
		t.Fatal("skill tool not registered in pipeline")
	}

	inputs := []harness.StepInput{{
		DedupID: "evt_1",
		Message: harness.InputMessage{
			GroupID: "t1",
			Content: harness.UserMessage{
				Blocks: []harness.UserContentBlock{{Type: "text", Text: "Run /manual and /model-only and /unknown"}},
			},
		},
	}}

	store.failList.Store(true)
	incDec, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   inputs,
	})
	if err != nil || len(incDec.InjectedMessages) != 1 || !incDec.InjectedMessages[0].Message.Source.Incomplete || incDec.InjectedMessages[0].Message.Source.Form != CatalogForm {
		t.Fatalf("unexpected incomplete pre-step decision: %+v, %v", incDec.InjectedMessages, err)
	}
	if discoveryErrs.Load() == 0 {
		t.Fatal("expected OnDiscoveryError on failed List")
	}

	errsBeforeLoadFail := discoveryErrs.Load()
	store.failList.Store(false)
	store.failLoad.Store(true)
	getFailDec, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   inputs,
		History:  []harness.Message{incDec.InjectedMessages[0].Message},
	})
	if err != nil || len(getFailDec.InjectedMessages) != 1 || discoveryErrs.Load() == errsBeforeLoadFail {
		t.Fatalf("expected catalog recovery and OnDiscoveryError on failed Load: %+v, errs=%d->%d, err=%v", getFailDec.InjectedMessages, errsBeforeLoadFail, discoveryErrs.Load(), err)
	}
	store.failLoad.Store(false)
	loadsBeforeRecovery := store.loadCalls.Load()
	recDec, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   inputs,
		History:  []harness.Message{incDec.InjectedMessages[0].Message},
	})
	if err != nil || len(recDec.InjectedMessages) != 2 {
		t.Fatalf("expected catalog update + manual invocation, got %+v, %v", recDec.InjectedMessages, err)
	}
	if store.loadCalls.Load()-loadsBeforeRecovery != 1 {
		t.Fatalf("expected 1 Load call (skipping model-only and unknown gestures), got %d", store.loadCalls.Load()-loadsBeforeRecovery)
	}
	catMsg := recDec.InjectedMessages[0].Message
	invMsg := recDec.InjectedMessages[1].Message
	if !catMsg.Source.Update || catMsg.Source.Incomplete || catMsg.Source.Form != CatalogForm {
		t.Fatalf("unexpected recovered catalog source: %+v", catMsg.Source)
	}
	if invMsg.Source.Kind != harness.MessageSourceSkillInvocation || invMsg.Source.Name != "manual" || invMsg.Source.Form != skill.InvocationForm || !strings.Contains(invMsg.Text, "MANUAL_BODY") {
		t.Fatalf("unexpected invocation message: %+v", invMsg)
	}

	dedupDec, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{DedupID: "evt_2", Message: harness.InputMessage{Content: harness.UserMessage{Text: "Continue"}}}},
		History:  []harness.Message{catMsg},
	})
	if err != nil || len(dedupDec.InjectedMessages) != 0 {
		t.Fatalf("expected unchanged catalog dedup, got %+v, %v", dedupDec.InjectedMessages, err)
	}

	compactDec, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{DedupID: "evt_3", Message: harness.InputMessage{Content: harness.UserMessage{Text: "After compaction"}}}},
		History: []harness.Message{
			harness.UserMessage{Text: "summary", Source: &harness.UserMessageSource{Kind: harness.MessageSourceCompactionCheckpoint}},
		},
	})
	if err != nil || len(compactDec.InjectedMessages) != 1 || !compactDec.InjectedMessages[0].Message.Source.Update {
		t.Fatalf("expected update catalog after compaction checkpoint, got %+v, %v", compactDec.InjectedMessages, err)
	}

	store.skills = nil
	deletedDec, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{DedupID: "evt_4", Message: harness.InputMessage{Content: harness.UserMessage{Text: "All deleted"}}}},
		History:  []harness.Message{catMsg},
	})
	if err != nil || len(deletedDec.InjectedMessages) != 1 || !deletedDec.InjectedMessages[0].Message.Source.Update || len(deletedDec.InjectedMessages[0].Message.Source.Entries) != 0 {
		t.Fatalf("expected explicit empty replacement catalog, got %+v, %v", deletedDec.InjectedMessages, err)
	}

	emptyFresh, err := pipeline.PrepareStep(t.Context(), harness.PrepareStepInput{
		ThreadID: "t1",
		Inputs:   []harness.StepInput{{DedupID: "evt_5", Message: harness.InputMessage{Content: harness.UserMessage{Text: "Empty"}}}},
	})
	if err != nil || len(emptyFresh.InjectedMessages) != 0 {
		t.Fatalf("expected no catalog when fresh session has no skills, got %+v, %v", emptyFresh.InjectedMessages, err)
	}
}

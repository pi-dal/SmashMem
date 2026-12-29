package llm

import (
	"github.com/buildsense-ai/pledge-mem/core/knowledge"
	"github.com/buildsense-ai/pledge-mem/pgstore"
	"github.com/pi-dal/smashmem/internal/store"
	"strings"
	"testing"
)

func TestMultiCitationPrefersSupportingResultOverInitialTask(t *testing.T) {
	user := distillStep{isTask: true, cleanBody: "Please review the importer.", artifact: pgstore.HGArtifact{ProjectionID: "request"}}
	answer := distillStep{isConclusion: true, cleanBody: "Importer verification retained all 926 matched tool pairs.", artifact: pgstore.HGArtifact{ProjectionID: "answer"}}
	c := rawProposalCandidate{Title: "Importer verification", Body: answer.cleanBody, EvidenceIDs: []string{"request", "answer"}}
	var seen []memoryFingerprint
	ps, _, _ := validateAndDeduplicateCandidates([]rawProposalCandidate{c}, []distillStep{user, answer}, map[string]distillStep{"answer": answer, "request": user}, "", "", &seen)
	if len(ps) != 1 || ps[0].projectionID != "answer" || len(ps[0].manifest) != 2 || ps[0].manifest[0] != "answer" {
		t.Fatalf("expected primary answer and both citations, got %+v", ps)
	}
}

func TestKeepCompleteAnswerWhenItFitsBoundedPrompt(t *testing.T) {
	answer := strings.Repeat("测", 350) + "retain the middle verdict" + strings.Repeat("试", 350)
	all := []distillStep{{idx: 1, isConclusion: true, artifact: pgstore.HGArtifact{ProjectionID: "proj-42"}, step: store.ThreadStep{Role: "assistant"}, cleanBody: answer}}
	got := selectDistillEvidence(all, knowledge.ContextRouteDecision{Route: knowledge.RouteBoundedDiscriminative}, 2400)
	if len(got) != 1 || got[0].cleanBody != answer {
		t.Fatal("omitted the middle of an answer that fits in full")
	}
}

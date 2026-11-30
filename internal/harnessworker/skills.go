package harnessworker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

const maxHarnessSkillResponseBytes = 16 << 20

func (w *Worker) prepareSkillInjections(
	ctx context.Context,
	session db.Session,
	claim db.HarnessTurnClaim,
	token string,
	history []cloudharness.Message,
	summaryUpTo *int64,
	inputs []cloudharness.StepInput,
) ([]codesessions.HarnessInjectedMessage, error) {
	snapshot := session.AgentSnapshot
	if claim.Subagent != nil {
		snapshot = claim.Subagent.AgentSnapshot
	}
	hasSkills, err := codesessions.AgentSnapshotHasSkills(snapshot)
	if err != nil || !hasSkills {
		return nil, err
	}
	catalog, err := w.fetchHarnessSkills(ctx, claim, token, "")
	incomplete := false
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		w.logger.WarnContext(ctx, "harness skill catalog discovery failed", "turn_id", claim.Lease.Ref.UUID, "error", err)
		incomplete = true
		catalog = nil
	}
	entries := codesessions.HarnessSkillCatalogEntries(catalog)
	digest := codesessions.DigestHarnessSkillCatalog(entries, incomplete)
	visibleDigest, visibleFound := visibleSkillCatalogDigest(history)
	published := visibleFound || summaryUpTo != nil
	var injected []codesessions.HarnessInjectedMessage
	if !(visibleFound && visibleDigest == digest) && (visibleFound || len(entries) > 0 || incomplete) {
		message := codesessions.RenderHarnessSkillCatalogMessage(entries, incomplete, published)
		injected = append(injected, codesessions.HarnessInjectedMessage{
			ID:     skillInjectionBaseID(claim, inputs) + ":skill-catalog:" + digest[:12],
			Text:   message.Text,
			Source: message.Source,
		})
	}
	if claim.Subagent == nil && claim.Task.Kind == "" && len(catalog) > 0 && len(inputs) > 0 {
		if user, ok := inputs[0].Message.Content.(cloudharness.UserMessage); ok {
			invocations, err := w.loadExplicitSkillInvocations(ctx, claim, token, inputs[0].DedupID, user.Text, catalog)
			if err != nil {
				return nil, err
			}
			injected = append(injected, invocations...)
		}
	}
	return injected, nil
}

func (w *Worker) loadExplicitSkillInvocations(
	ctx context.Context,
	claim db.HarnessTurnClaim,
	token string,
	inputID string,
	userText string,
	catalog []codesessions.HarnessSkillDefinition,
) ([]codesessions.HarnessInjectedMessage, error) {
	gestures := codesessions.ExtractHarnessSkillGestures(userText)
	if len(gestures) == 0 {
		return nil, nil
	}
	byName := make(map[string]codesessions.HarnessSkillDefinition, len(catalog))
	for _, skill := range catalog {
		byName[skill.Name] = skill
	}
	var injected []codesessions.HarnessInjectedMessage
	for _, name := range gestures {
		summary, ok := byName[name]
		if !ok || !summary.UserInvocable {
			continue
		}
		loaded, err := w.fetchHarnessSkills(ctx, claim, token, summary.Directory)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			w.logger.WarnContext(ctx, "harness explicit skill invocation failed", "turn_id", claim.Lease.Ref.UUID, "skill", name, "error", err)
			continue
		}
		if len(loaded) != 1 || loaded[0].Name != name || !loaded[0].UserInvocable {
			continue
		}
		injected = append(injected, codesessions.HarnessInjectedMessage{
			ID:   inputID + ":skill-invocation:" + name,
			Text: codesessions.RenderHarnessSkillContent(loaded[0]),
			Source: &cloudharness.UserMessageSource{
				Kind: cloudharness.MessageSourceSkillInvocation,
				Name: name,
			},
		})
	}
	return injected, nil
}

func (w *Worker) fetchHarnessSkills(ctx context.Context, claim db.HarnessTurnClaim, token string, directory string) ([]codesessions.HarnessSkillDefinition, error) {
	endpoint, err := url.JoinPath(w.apiURL, "v2", "ccr-sessions", claim.CodeSession.ExternalID, "harness", "turns", claim.Lease.Ref.UUID, "skills")
	if err != nil {
		return nil, err
	}
	if directory != "" {
		endpoint += "?directory=" + url.QueryEscape(directory)
	}
	client := llmproviders.NewHTTPClient(0)
	response, err := sendSandboxToolRequest(ctx, client, http.MethodGet, endpoint, token)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("harness skill gateway returned HTTP %d", response.StatusCode)
	}
	var payload codesessions.HarnessSkillCatalogResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, maxHarnessSkillResponseBytes)).Decode(&payload); err != nil {
		return nil, err
	}
	return codesessions.ParseHarnessSkillCatalog(payload.Skills)
}

func visibleSkillCatalogDigest(history []cloudharness.Message) (string, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		user, ok := history[i].(cloudharness.UserMessage)
		if !ok || user.Source == nil || user.Source.Kind != cloudharness.MessageSourceSkillCatalog {
			continue
		}
		return codesessions.DigestHarnessSkillCatalog(user.Source.Entries, user.Source.Incomplete), true
	}
	return "", false
}

func skillInjectionBaseID(claim db.HarnessTurnClaim, inputs []cloudharness.StepInput) string {
	if len(inputs) > 0 && inputs[0].DedupID != "" {
		return inputs[0].DedupID
	}
	if claim.Task.UUID != "" {
		return claim.Task.UUID
	}
	return claim.Lease.Ref.UUID
}

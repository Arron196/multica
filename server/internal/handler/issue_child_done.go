package handler

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// notifyParentOfChildStatusChange posts a top-level system comment when a
// child issue transitions into `done` or `in_review`.
//
// Two paths diverge after the shared guards:
//   - done → postChildDoneOnParent: comment on the PARENT issue, with
//     parent-terminal and member-assignee skip guards.
//   - in_review → postChildInReviewOnChild: comment on the CHILD issue,
//     no parent-terminal check, no member skip.
func (h *Handler) notifyParentOfChildStatusChange(ctx context.Context, prev, issue db.Issue) {
	if !issue.ParentIssueID.Valid {
		return
	}
	if prev.Status == issue.Status || (issue.Status != "done" && issue.Status != "in_review") {
		return
	}
	parent, err := h.Queries.GetIssue(ctx, issue.ParentIssueID)
	if err != nil {
		slog.Warn("child status change: failed to load parent",
			"error", err,
			"child_id", uuidToString(issue.ID),
			"parent_id", uuidToString(issue.ParentIssueID))
		return
	}

	// Parent-terminal and member-assignee guards apply ONLY to the done
	// path. For in_review the comment lands on the child issue and the
	// parent's lifecycle state is irrelevant.
	if issue.Status == "done" {
		if parent.Status == "done" || parent.Status == "cancelled" {
			return
		}
		if parent.AssigneeType.Valid && parent.AssigneeType.String == "member" {
			return
		}
	}

	switch issue.Status {
	case "done":
		h.postChildDoneOnParent(ctx, parent, issue)
	case "in_review":
		h.postChildInReviewOnChild(ctx, parent, issue)
	}
}

// postChildDoneOnParent posts the "is done" system comment on the parent
// issue and dispatches the parent-assignee trigger. This is the extracted
// original done path — behaviour is unchanged.
func (h *Handler) postChildDoneOnParent(ctx context.Context, parent, child db.Issue) {
	prefix := h.getIssuePrefix(ctx, child.WorkspaceID)
	identifier := prefix + "-" + strconv.Itoa(int(child.Number))
	childID := uuidToString(child.ID)
	title := sanitizeChildTitleForSystemComment(child.Title)
	mentionPrefix := h.buildParentAssigneeMention(ctx, parent)

	content := fmt.Sprintf(
		"%sSub-issue [%s](mention://issue/%s) — \"%s\" — is done. Confirm whether to advance the next step on this parent (and promote any waiting `backlog` sub-issues).",
		mentionPrefix, identifier, childID, title,
	)

	comment, err := h.Queries.CreateComment(ctx, db.CreateCommentParams{
		IssueID:     parent.ID,
		WorkspaceID: parent.WorkspaceID,
		AuthorType:  "system",
		AuthorID:    pgtype.UUID{Valid: true},
		Content:     content,
		Type:        "system",
		ParentID:    pgtype.UUID{Valid: false},
	})
	if err != nil {
		slog.Warn("child status change: create system comment failed",
			"error", err,
			"child_id", childID,
			"parent_id", uuidToString(parent.ID))
		return
	}

	h.publish(protocol.EventCommentCreated, uuidToString(parent.WorkspaceID), "system", "", map[string]any{
		"comment":             commentToResponse(comment, nil, nil),
		"issue_title":         parent.Title,
		"issue_assignee_type": textToPtr(parent.AssigneeType),
		"issue_assignee_id":   uuidToPtr(parent.AssigneeID),
		"issue_status":        parent.Status,
	})

	h.dispatchParentAssigneeTrigger(ctx, parent, child, comment)
}

// postChildInReviewOnChild posts the "is now in review" system comment on
// the CHILD issue (not the parent) and dispatches a trigger that targets
// the parent assignee on the child issue. This lets the parent's leader
// coordinate code review directly on the child.
func (h *Handler) postChildInReviewOnChild(ctx context.Context, parent, child db.Issue) {
	prefix := h.getIssuePrefix(ctx, child.WorkspaceID)
	identifier := prefix + "-" + strconv.Itoa(int(child.Number))
	childID := uuidToString(child.ID)
	title := sanitizeChildTitleForSystemComment(child.Title)
	mentionPrefix := h.buildParentAssigneeMention(ctx, parent)

	content := fmt.Sprintf(
		"%sSub-issue [%s](mention://issue/%s) — \"%s\" — is now in review. Coordinate code review and approve or request changes.",
		mentionPrefix, identifier, childID, title,
	)

	// Comment goes to the CHILD issue.
	comment, err := h.Queries.CreateComment(ctx, db.CreateCommentParams{
		IssueID:     child.ID,
		WorkspaceID: child.WorkspaceID,
		AuthorType:  "system",
		AuthorID:    pgtype.UUID{Valid: true},
		Content:     content,
		Type:        "system",
		ParentID:    pgtype.UUID{Valid: false},
	})
	if err != nil {
		slog.Warn("child in_review: create system comment failed",
			"error", err,
			"child_id", childID,
			"parent_id", uuidToString(parent.ID))
		return
	}

	// WebSocket event targets the CHILD issue.
	h.publish(protocol.EventCommentCreated, uuidToString(child.WorkspaceID), "system", "", map[string]any{
		"comment":             commentToResponse(comment, nil, nil),
		"issue_title":         child.Title,
		"issue_assignee_type": textToPtr(child.AssigneeType),
		"issue_assignee_id":   uuidToPtr(child.AssigneeID),
		"issue_status":        child.Status,
	})

	// Dispatch the parent assignee trigger on the CHILD issue.
	h.dispatchChildAssigneeTrigger(ctx, parent, child, comment)
}

// sanitizeChildTitleForSystemComment removes mention-style markdown from a
// child issue's title before it is embedded into the parent's system
// comment. Smuggled mentions are already harmless on the listener path
// (notification + subscriber listeners both skip system comments), but the
// timeline still renders the title verbatim — stripping the markdown keeps
// the rendered comment readable and stops a maliciously titled child issue
// from looking like a directive ("@all please look").
func sanitizeChildTitleForSystemComment(title string) string {
	// Replace any markdown link target so the regex no longer matches it,
	// while preserving the human-readable label text. `]` and `(` are the
	// minimum delimiters of the mention regex; replacing the `(` is enough
	// to break the match without mangling the label.
	cleaned := strings.ReplaceAll(title, "](mention://", "] (mention-stripped://")
	return cleaned
}

// buildParentAssigneeMention returns the markdown prefix that the system
// comment should lead with, including a trailing space, so the body reads
// like a normal mention-led comment. Returns the empty string when the
// parent has no assignee or the assignee row could not be loaded.
func (h *Handler) buildParentAssigneeMention(ctx context.Context, parent db.Issue) string {
	if !parent.AssigneeType.Valid || !parent.AssigneeID.Valid {
		return ""
	}
	label, ok := h.resolveAssigneeMentionLabel(ctx, parent.WorkspaceID, parent.AssigneeType.String, parent.AssigneeID)
	if !ok {
		return ""
	}
	return fmt.Sprintf("[@%s](mention://%s/%s) ", label, parent.AssigneeType.String, uuidToString(parent.AssigneeID))
}

// resolveAssigneeMentionLabel returns the label text to render inside the
// mention link. The label is for human display only — the mention regex
// keys off the URL path, not the label — but a sensible fallback keeps the
// rendered comment legible if the frontend has not pre-loaded the assignee.
// Returns ok=false when the assignee row cannot be loaded; the caller
// should then omit the mention entirely rather than emit a broken link.
func (h *Handler) resolveAssigneeMentionLabel(ctx context.Context, workspaceID pgtype.UUID, assigneeType string, assigneeID pgtype.UUID) (string, bool) {
	switch assigneeType {
	case "agent":
		agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{
			ID:          assigneeID,
			WorkspaceID: workspaceID,
		})
		if err != nil {
			return "", false
		}
		return sanitizeMentionLabel(agent.Name), true
	case "squad":
		squad, err := h.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{
			ID:          assigneeID,
			WorkspaceID: workspaceID,
		})
		if err != nil {
			return "", false
		}
		return sanitizeMentionLabel(squad.Name), true
	}
	return "", false
}

// sanitizeMentionLabel strips characters that would break the mention
// markdown if a name contained them. The mention regex is non-greedy on the
// label, so a stray `]` would short-circuit it. Names with `]` are
// vanishingly rare but cheap to defend against.
func sanitizeMentionLabel(name string) string {
	cleaned := strings.ReplaceAll(name, "]", "")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return "assignee"
	}
	return cleaned
}

// dispatchParentAssigneeTrigger fires the explicit side effect for the
// done path — an agent task for agent or squad-leader assignees on the
// parent issue. Member assignees never reach this code path.
func (h *Handler) dispatchParentAssigneeTrigger(ctx context.Context, parent, child db.Issue, systemComment db.Comment) {
	if !parent.AssigneeType.Valid || !parent.AssigneeID.Valid {
		return
	}

	switch parent.AssigneeType.String {
	case "agent":
		h.triggerChildDoneAgent(ctx, parent, child, systemComment.ID)
	case "squad":
		h.triggerChildDoneSquad(ctx, parent, child, systemComment.ID)
	}
}

// dispatchChildAssigneeTrigger fires the explicit side effect for the
// in_review path — an agent task for agent or squad-leader assignees on
// the CHILD issue. This lets the parent assignee coordinate code review
// directly on the child.
func (h *Handler) dispatchChildAssigneeTrigger(ctx context.Context, parent, child db.Issue, systemComment db.Comment) {
	if !parent.AssigneeType.Valid || !parent.AssigneeID.Valid {
		return
	}

	switch parent.AssigneeType.String {
	case "agent":
		h.triggerChildReviewAgent(ctx, parent, child, systemComment.ID)
	case "squad":
		h.triggerChildReviewSquad(ctx, parent, child, systemComment.ID)
	}
}

// triggerChildDoneAgent enqueues a mention-style task for the parent's
// agent assignee on the PARENT issue, applying the self-trigger guard.
func (h *Handler) triggerChildDoneAgent(ctx context.Context, parent, child db.Issue, triggerCommentID pgtype.UUID) {
	if owner := h.effectiveChildAgentOwner(ctx, child); owner.Valid &&
		uuidToString(owner) == uuidToString(parent.AssigneeID) {
		return
	}

	agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{
		ID:          parent.AssigneeID,
		WorkspaceID: parent.WorkspaceID,
	})
	if err != nil || !agent.RuntimeID.Valid || agent.ArchivedAt.Valid {
		return
	}

	hasPending, err := h.Queries.HasPendingTaskForIssueAndAgent(ctx, db.HasPendingTaskForIssueAndAgentParams{
		IssueID: parent.ID,
		AgentID: parent.AssigneeID,
	})
	if err != nil || hasPending {
		return
	}

	if _, err := h.TaskService.EnqueueTaskForMention(ctx, parent, parent.AssigneeID, triggerCommentID); err != nil {
		slog.Warn("child status change: enqueue parent agent task failed",
			"error", err,
			"parent_id", uuidToString(parent.ID),
			"agent_id", uuidToString(parent.AssigneeID))
	}
}

// triggerChildDoneSquad enqueues a leader-role task for the parent's squad
// assignee on the PARENT issue, applying the self-trigger guard.
func (h *Handler) triggerChildDoneSquad(ctx context.Context, parent, child db.Issue, triggerCommentID pgtype.UUID) {
	squad, err := h.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{
		ID:          parent.AssigneeID,
		WorkspaceID: parent.WorkspaceID,
	})
	if err != nil {
		return
	}

	if childAssigneeIsSquad(child, parent.AssigneeID) {
		return
	}
	if owner := h.effectiveChildAgentOwner(ctx, child); owner.Valid &&
		uuidToString(owner) == uuidToString(squad.LeaderID) {
		return
	}

	agent, err := h.Queries.GetAgent(ctx, squad.LeaderID)
	if err != nil || !agent.RuntimeID.Valid || agent.ArchivedAt.Valid {
		return
	}

	hasPending, err := h.Queries.HasPendingTaskForIssueAndAgent(ctx, db.HasPendingTaskForIssueAndAgentParams{
		IssueID: parent.ID,
		AgentID: squad.LeaderID,
	})
	if err != nil || hasPending {
		return
	}

	if _, err := h.TaskService.EnqueueTaskForSquadLeader(ctx, parent, squad.LeaderID, triggerCommentID); err != nil {
		slog.Warn("child status change: enqueue parent squad leader task failed",
			"error", err,
			"parent_id", uuidToString(parent.ID),
			"squad_id", uuidToString(squad.ID),
			"leader_id", uuidToString(squad.LeaderID))
	}
}

// triggerChildReviewAgent enqueues a mention-style task for the parent's
// agent assignee on the CHILD issue. This lets the parent agent coordinate
// code review directly on the child. Self-trigger guard prevents loops.
func (h *Handler) triggerChildReviewAgent(ctx context.Context, parent, child db.Issue, triggerCommentID pgtype.UUID) {
	if owner := h.effectiveChildAgentOwner(ctx, child); owner.Valid &&
		uuidToString(owner) == uuidToString(parent.AssigneeID) {
		return
	}

	agent, err := h.Queries.GetAgentInWorkspace(ctx, db.GetAgentInWorkspaceParams{
		ID:          parent.AssigneeID,
		WorkspaceID: parent.WorkspaceID,
	})
	if err != nil || !agent.RuntimeID.Valid || agent.ArchivedAt.Valid {
		return
	}

	// Idempotency: check the CHILD issue for pending tasks.
	hasPending, err := h.Queries.HasPendingTaskForIssueAndAgent(ctx, db.HasPendingTaskForIssueAndAgentParams{
		IssueID: child.ID,
		AgentID: parent.AssigneeID,
	})
	if err != nil || hasPending {
		return
	}

	// Task is enqueued on the CHILD issue.
	if _, err := h.TaskService.EnqueueTaskForMention(ctx, child, parent.AssigneeID, triggerCommentID); err != nil {
		slog.Warn("child in_review: enqueue review agent task failed",
			"error", err,
			"child_id", uuidToString(child.ID),
			"agent_id", uuidToString(parent.AssigneeID))
	}
}

// triggerChildReviewSquad enqueues a leader-role task for the parent's
// squad assignee on the CHILD issue. This lets the squad leader coordinate
// code review directly on the child. Self-trigger guard prevents loops.
func (h *Handler) triggerChildReviewSquad(ctx context.Context, parent, child db.Issue, triggerCommentID pgtype.UUID) {
	squad, err := h.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{
		ID:          parent.AssigneeID,
		WorkspaceID: parent.WorkspaceID,
	})
	if err != nil {
		return
	}

	if childAssigneeIsSquad(child, parent.AssigneeID) {
		return
	}
	if owner := h.effectiveChildAgentOwner(ctx, child); owner.Valid &&
		uuidToString(owner) == uuidToString(squad.LeaderID) {
		return
	}

	agent, err := h.Queries.GetAgent(ctx, squad.LeaderID)
	if err != nil || !agent.RuntimeID.Valid || agent.ArchivedAt.Valid {
		return
	}

	// Idempotency: check the CHILD issue for pending tasks.
	hasPending, err := h.Queries.HasPendingTaskForIssueAndAgent(ctx, db.HasPendingTaskForIssueAndAgentParams{
		IssueID: child.ID,
		AgentID: squad.LeaderID,
	})
	if err != nil || hasPending {
		return
	}

	// Leader task is enqueued on the CHILD issue.
	if _, err := h.TaskService.EnqueueTaskForSquadLeader(ctx, child, squad.LeaderID, triggerCommentID); err != nil {
		slog.Warn("child in_review: enqueue review squad leader task failed",
			"error", err,
			"child_id", uuidToString(child.ID),
			"squad_id", uuidToString(squad.ID),
			"leader_id", uuidToString(squad.LeaderID))
	}
}

// effectiveChildAgentOwner returns the agent identity that effectively
// "owns" the child issue from the perspective of the child-done trigger.
func (h *Handler) effectiveChildAgentOwner(ctx context.Context, child db.Issue) pgtype.UUID {
	if !child.AssigneeType.Valid || !child.AssigneeID.Valid {
		return pgtype.UUID{}
	}
	switch child.AssigneeType.String {
	case "agent":
		return child.AssigneeID
	case "squad":
		squad, err := h.Queries.GetSquadInWorkspace(ctx, db.GetSquadInWorkspaceParams{
			ID:          child.AssigneeID,
			WorkspaceID: child.WorkspaceID,
		})
		if err != nil {
			return pgtype.UUID{}
		}
		return squad.LeaderID
	}
	return pgtype.UUID{}
}

func childAssigneeIsSquad(child db.Issue, squadID pgtype.UUID) bool {
	if !child.AssigneeType.Valid || child.AssigneeType.String != "squad" || !child.AssigneeID.Valid {
		return false
	}
	return uuidToString(child.AssigneeID) == uuidToString(squadID)
}

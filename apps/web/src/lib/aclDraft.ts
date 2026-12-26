// SPDX-License-Identifier: AGPL-3.0-or-later

// The ACL editor's draft as one value.
//
// A draft is text together with the policy revision it was started
// from. The two used to be kept apart — the text in state, the
// revision read from the page's props at save time — so a draft begun
// on revision 7 could be saved "expecting" revision 9 after a rollback,
// and the controller's stale-revision check, which exists to stop
// exactly that overwrite, passed.
//
// null means nothing is being edited.

export type AclDraft = { text: string; base: number } | null;

// startDraft begins a draft from the saved policy, or from other text
// (an example) meant to replace it.
export function startDraft(text: string, revision: number): NonNullable<AclDraft> {
  return { text, base: revision };
}

// isDirty reports whether saving would change anything.
export function isDirty(draft: AclDraft, saved: string): boolean {
  return draft !== null && draft.text !== saved;
}

// isStale reports whether the policy changed after the draft was
// started. Saving it then would undo someone's change.
export function isStale(draft: AclDraft, revision: number): boolean {
  return draft !== null && draft.base !== revision;
}

// rebase keeps the text and moves the draft onto the current revision:
// the writer has seen that the policy changed and saves over it anyway.
export function rebase(draft: NonNullable<AclDraft>, revision: number): NonNullable<AclDraft> {
  return { text: draft.text, base: revision };
}

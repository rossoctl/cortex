package pipeline

import "testing"

func TestSubjectIdentity(t *testing.T) {
	id := SubjectIdentity("member")
	if got := id.Subject(); got != "member" {
		t.Errorf("Subject() = %q, want %q", got, "member")
	}
	if got := id.ClientID(); got != "" {
		t.Errorf("ClientID() = %q, want empty", got)
	}
	if got := id.Scopes(); got != nil {
		t.Errorf("Scopes() = %v, want nil", got)
	}
	snap := SnapshotIdentity(&Context{Identity: id})
	if snap == nil || snap.Subject != "member" {
		t.Errorf("SnapshotIdentity = %+v, want subject %q", snap, "member")
	}
}

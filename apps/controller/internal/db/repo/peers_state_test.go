// SPDX-License-Identifier: AGPL-3.0-or-later

package repo

import "testing"

func TestPeerInMesh(t *testing.T) {
	cases := []struct {
		approval, status string
		want             bool
	}{
		{ApprovalApproved, StatusOnline, true},
		{ApprovalApproved, StatusOffline, true},
		{ApprovalApproved, StatusDisabled, false},
		{ApprovalPending, StatusOnline, false},
		{ApprovalRejected, StatusOffline, false},
		{ApprovalPending, StatusDisabled, false},
	}
	for _, c := range cases {
		p := &Peer{ApprovalStatus: c.approval, Status: c.status}
		if got := p.InMesh(); got != c.want {
			t.Errorf("%s/%s: InMesh = %v, want %v", c.approval, c.status, got, c.want)
		}
	}
	if (*Peer)(nil).InMesh() {
		t.Error("no peer is in the mesh")
	}
}

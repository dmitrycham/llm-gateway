package permission_test

import (
	"testing"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/permission"
)

// The matrix of spec FR-02, written out again: a changed cell must fail here.
func TestAllows(t *testing.T) {
	cases := []struct {
		permission    permission.Permission
		owner, editor bool
	}{
		{permission.ViewDocuments, true, true},
		{permission.UploadDocuments, true, true},
		{permission.DeleteDocuments, true, false},
		{permission.ViewUsage, true, false},
		{permission.ChangeBudgets, true, false},
		{permission.ChangeEmbeddingProfile, true, false},
		{permission.ManageMembers, true, false},
		{permission.ManageWebhooks, true, false},
		{permission.Permission("unknown"), false, false},
		{permission.Permission(""), false, false},
	}
	for _, tc := range cases {
		t.Run(string(tc.permission), func(t *testing.T) {
			for role, want := range map[string]bool{
				"owner": tc.owner, "editor": tc.editor,
				"admin": false, "viewer": false, "Owner": false, "": false,
			} {
				if got := permission.Allows(role, tc.permission); got != want {
					t.Errorf("Allows(%q, %q) = %v, want %v", role, tc.permission, got, want)
				}
			}
		})
	}
}

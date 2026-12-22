// Package permission is the matrix of spec FR-02: what each role of a workspace may do.
package permission

import "github.com/dmitrycham/llm-gateway/services/go-api/internal/store"

// Permission is one row of the matrix.
type Permission string

// The rows of the matrix.
const (
	ViewDocuments Permission = "view_documents"
	// UploadDocuments is uploading and reindexing.
	UploadDocuments Permission = "upload_documents"
	DeleteDocuments Permission = "delete_documents"
	// ViewUsage is seeing the usage and the budgets.
	ViewUsage Permission = "view_usage"
	// ChangeBudgets is changing the budgets and limits of the sites.
	ChangeBudgets          Permission = "change_budgets"
	ChangeEmbeddingProfile Permission = "change_embedding_profile"
	// ManageMembers is managing the members and the sites.
	ManageMembers  Permission = "manage_members"
	ManageWebhooks Permission = "manage_webhooks"
)

// matrix has the roles of each permission.
var matrix = map[Permission]map[string]bool{
	ViewDocuments:          {store.RoleOwner: true, store.RoleEditor: true},
	UploadDocuments:        {store.RoleOwner: true, store.RoleEditor: true},
	DeleteDocuments:        {store.RoleOwner: true},
	ViewUsage:              {store.RoleOwner: true},
	ChangeBudgets:          {store.RoleOwner: true},
	ChangeEmbeddingProfile: {store.RoleOwner: true},
	ManageMembers:          {store.RoleOwner: true},
	ManageWebhooks:         {store.RoleOwner: true},
}

// Allows reports whether the role has the permission. It is false for an unknown role or
// permission.
func Allows(role string, p Permission) bool {
	return matrix[p][role]
}

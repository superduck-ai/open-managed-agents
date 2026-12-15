package sessions

import (
	"context"
	"encoding/json"
	"github.com/superduck-ai/open-managed-agents/internal/sessionports"
	"log/slog"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/brainattachments"
	attremote "github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment/remote"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/eventpayload"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/sessionfanout"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
	"github.com/superduck-ai/open-managed-agents/internal/webhooks"

	"github.com/go-chi/chi/v5"
)

const maxSessionBodySize = 4 << 20
const maxSessionCreateBodySize = sessioncontract.MaxCreateBodyBytes

type Handler struct {
	attachments             codesessions.SessionAttachmentStore
	imageAttachments        *attremote.Store
	fileLookup              brainattachments.FileLookup
	fileObjects             storage.ObjectStore
	secretService           *secrets.Service
	eventPayloads           *eventpayload.Store
	cfg                     config.Config
	db                      *db.DB
	codeSessions            *codesessions.Service
	webhooks                webhookEnqueuer
	sandboxReclaims         sandboxReclaimer
	cloudHarnessInitializer CloudHarnessSessionInitializer
	logger                  *slog.Logger
	errorAdapter            *httpapi.ErrorAdapter
	router                  chi.Router
	streams                 *streamHub
	eventBus                sessionfanout.EventBus
	previews                *workerPreviewConverter
	eventObserver           SessionEventObserver
	admitExecution          func(context.Context, string, string, string, bool) error
	resolveIdentity         func(context.Context, auth.Principal, string) (string, error)
	enqueueTitle            db.SessionTitleEnqueuer
	ports                   *sessionports.Settings
	eventLocks              sessionEventLock
	modelCapabilities       *modelcaps.Store
}

type SessionEventObserver interface {
	ObserveSessionEvents(context.Context, []db.SessionEvent)
}

func (h *Handler) WithModelCapabilities(capabilities *modelcaps.Store) *Handler {
	h.modelCapabilities = capabilities
	return h
}

func (h *Handler) WithSessionEventObserver(observer SessionEventObserver) {
	if h != nil {
		h.eventObserver = observer
	}
}

type CloudHarnessSessionInitializer interface {
	InitializeCloudHarnessSession(context.Context, db.Environment, db.Session) error
}

func (h *Handler) WithCloudHarnessInitializer(initializer CloudHarnessSessionInitializer) *Handler {
	if h != nil {
		h.cloudHarnessInitializer = initializer
	}
	return h
}

type sandboxReclaimer interface {
	EnqueueRemovedSession(context.Context, db.Session) error
}

type webhookEnqueuer interface {
	Enqueue(context.Context, webhooks.EnqueueInput)
}

type pageResponse[T any] struct {
	Data     []T     `json:"data"`
	NextPage *string `json:"next_page"`
}

type sessionListPageResponse struct {
	Data     []sessionResponse `json:"data"`
	NextPage *string           `json:"next_page"`
	PrevPage *string           `json:"prev_page"`
}

type sessionResponse struct {
	ID                 string            `json:"id"`
	Agent              json.RawMessage   `json:"agent"`
	ArchivedAt         *string           `json:"archived_at"`
	Budget             json.RawMessage   `json:"budget"`
	CreatedAt          string            `json:"created_at"`
	DeploymentID       *string           `json:"deployment_id,omitempty"`
	EnvironmentID      string            `json:"environment_id"`
	ExecutionRuntime   string            `json:"execution_runtime,omitempty"`
	Metadata           json.RawMessage   `json:"metadata"`
	OutcomeEvaluations json.RawMessage   `json:"outcome_evaluations"`
	Resources          []json.RawMessage `json:"resources"`
	Stats              json.RawMessage   `json:"stats"`
	Status             string            `json:"status"`
	Title              *string           `json:"title"`
	Type               string            `json:"type"`
	UpdatedAt          string            `json:"updated_at"`
	Usage              json.RawMessage   `json:"usage"`
	VaultIDs           []string          `json:"vault_ids"`
}

type threadResponse struct {
	ID             string          `json:"id"`
	Agent          json.RawMessage `json:"agent"`
	ArchivedAt     *string         `json:"archived_at"`
	CreatedAt      string          `json:"created_at"`
	ParentThreadID *string         `json:"parent_thread_id"`
	SessionID      string          `json:"session_id"`
	Stats          json.RawMessage `json:"stats"`
	Status         string          `json:"status"`
	Type           string          `json:"type"`
	UpdatedAt      string          `json:"updated_at"`
	Usage          json.RawMessage `json:"usage"`
	WorkflowRunID  *string         `json:"workflow_run_id"`
}

type deleteResponse struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

type sendEventsResponse struct {
	Data []json.RawMessage `json:"data,omitempty"`
}

type sessionCreateRequest struct {
	identityBinding *db.InsertSessionIdentityParams
	sessionMutationRequest
	InitialEvents    json.RawMessage `json:"initial_events"`
	IdentityID       json.RawMessage `json:"identity_id"`
	ExecutionRuntime json.RawMessage `json:"execution_runtime"`
}

type sessionMutationRequest struct {
	Agent         json.RawMessage `json:"agent"`
	Budget        json.RawMessage `json:"budget"`
	EnvironmentID json.RawMessage `json:"environment_id"`
	Metadata      json.RawMessage `json:"metadata"`
	Resources     json.RawMessage `json:"resources"`
	Title         json.RawMessage `json:"title"`
	VaultIDs      json.RawMessage `json:"vault_ids"`
}

type sessionEventsRequest struct {
	Events json.RawMessage `json:"events"`
}

type sessionResourceRequest struct {
	AuthorizationToken json.RawMessage `json:"authorization_token"`
	Access             json.RawMessage `json:"access"`
	Checkout           json.RawMessage `json:"checkout"`
	Description        json.RawMessage `json:"description"`
	FileID             json.RawMessage `json:"file_id"`
	Instructions       json.RawMessage `json:"instructions"`
	MemoryStoreID      json.RawMessage `json:"memory_store_id"`
	MountPath          json.RawMessage `json:"mount_path"`
	Name               json.RawMessage `json:"name"`
	Source             json.RawMessage `json:"source"`
	Type               json.RawMessage `json:"type"`
	URL                json.RawMessage `json:"url"`
}

type sessionResourceUpdateRequest struct {
	AuthorizationToken json.RawMessage `json:"authorization_token"`
}

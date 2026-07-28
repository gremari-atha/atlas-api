package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/hibiken/asynq"
)

// Task names matching the old system constants
const (
	TypeUnfreezeAccount      = "unfreezeAccount"
	TypeAccountSubsEndNotify = "accountSubsEndNotify"
	TypeSubsEndDisable       = "subsEndDisableAccount"
	TypeNetflixResetPassword = "netflixResetPassword"
	TypeEmailDisconnect      = "email:disconnect"
	TypeEmailHealthCheck     = "email:health-check"
	QueueEmailAgg            = "emailagg"
)

// BasePayload wraps task data with tenant and task ID context
type BasePayload[T any] struct {
	TenantID string `json:"tenant_id"`
	TaskID   string `json:"task_id,omitempty"`
	Data     T      `json:"data"`
}

// UnfreezeAccountPayload data details
type UnfreezeAccountPayload struct {
	AccountID int64 `json:"accountId,string"`
}

// AccountSubsEndNotifyPayload data details
type AccountSubsEndNotifyPayload struct {
	Message string `json:"message"`
}

// SubsEndDisableAccountPayload data details
type SubsEndDisableAccountPayload struct {
	AccountID int64 `json:"accountId,string"`
}

// NetflixResetPasswordPayload data details
type NetflixResetPasswordPayload struct {
	AccountID int64  `json:"accountId,string"`
	Email     string `json:"email"`
	Password  string `json:"password,omitempty"`
}

// EmailDisconnectPayload data details
type EmailDisconnectPayload struct {
	TenantID       string `json:"tenant_id"`
	EmailAccountID string `json:"email_account_id"`
	RequestedBy    string `json:"requested_by"`
}

// EmailHealthCheckPayload is the emailagg health-check contract.
type EmailHealthCheckPayload struct {
	TenantID       string `json:"tenant_id"`
	EmailAccountID string `json:"email_account_id"`
	RequestedBy    string `json:"requested_by"`
}

// Client manages task enqueuing using Asynq
type Client struct {
	asynqClient *asynq.Client
}

// NewClient constructs a new Asynq enqueuer client
func NewClient(redisURL string) (*Client, error) {
	opt, err := asynq.ParseRedisURI(redisURL)
	if err != nil {
		return nil, fmt.Errorf("failed to parse redis url for asynq: %w", err)
	}

	return &Client{
		asynqClient: asynq.NewClient(opt),
	}, nil
}

// Close releases Asynq client resources
func (c *Client) Close() error {
	return c.asynqClient.Close()
}

// EnqueueTask serializes and enqueues a generic task to run at a specific time (optional delay)
func EnqueueTask[T any](c *Client, ctx context.Context, taskType string, tenantID string, taskID string, data T, runAt time.Time) error {
	payload := BasePayload[T]{
		TenantID: tenantID,
		TaskID:   taskID,
		Data:     data,
	}

	bytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal task payload: %w", err)
	}

	task := asynq.NewTask(taskType, bytes)

	var opts []asynq.Option
	if !runAt.IsZero() && runAt.After(time.Now()) {
		opts = append(opts, asynq.ProcessAt(runAt))
	}

	_, err = c.asynqClient.EnqueueContext(ctx, task, opts...)
	if err != nil {
		return fmt.Errorf("failed to enqueue task: %w", err)
	}

	return nil
}

// NewEmailDisconnectTask constructs the flat payload consumed by emailagg.
func NewEmailDisconnectTask(payload EmailDisconnectPayload) (*asynq.Task, error) {
	return newEmailAggTask(TypeEmailDisconnect, payload)
}

// NewEmailHealthCheckTask constructs the flat payload consumed by emailagg.
func NewEmailHealthCheckTask(payload EmailHealthCheckPayload) (*asynq.Task, error) {
	return newEmailAggTask(TypeEmailHealthCheck, payload)
}

func newEmailAggTask(taskType string, payload any) (*asynq.Task, error) {
	bytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal emailagg task payload: %w", err)
	}

	return asynq.NewTask(taskType, bytes), nil
}

// EnqueueEmailDisconnect sends a disconnect task only to the emailagg queue.
func EnqueueEmailDisconnect(c *Client, ctx context.Context, payload EmailDisconnectPayload) error {
	task, err := NewEmailDisconnectTask(payload)
	if err != nil {
		return err
	}

	return enqueueEmailAggTask(c, ctx, task)
}

// EnqueueEmailHealthCheck sends a health-check task only to the emailagg queue.
func EnqueueEmailHealthCheck(c *Client, ctx context.Context, payload EmailHealthCheckPayload) error {
	task, err := NewEmailHealthCheckTask(payload)
	if err != nil {
		return err
	}

	return enqueueEmailAggTask(c, ctx, task)
}

func enqueueEmailAggTask(c *Client, ctx context.Context, task *asynq.Task) error {
	_, err := c.asynqClient.EnqueueContext(ctx, task, asynq.Queue(QueueEmailAgg))
	if err != nil {
		return fmt.Errorf("failed to enqueue emailagg task: %w", err)
	}

	return nil
}

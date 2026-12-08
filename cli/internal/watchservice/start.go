package watchservice

import "context"

type NotificationTask struct {
	LaunchAgent  string `json:"launch_agent,omitempty"`
	Dispatch     bool   `json:"dispatch"`
	PrepareOnly  bool   `json:"prepare_only,omitempty"`
	ExistingOnly bool   `json:"existing_only,omitempty"`
	CLI          string `json:"cli"`
	Home         string `json:"home"`
	Server       string `json:"server"`
	Scope        string `json:"scope"`
	AgentID      string `json:"agent_id"`
	PrincipalID  string `json:"principal_id"`
}

func StartNotifications(ctx context.Context, task NotificationTask) (Result, error) {
	return platformStartNotifications(ctx, task)
}

// TransitionDispatch stops or converts an existing account service during unbind.
// Its caller holds the account admission lock and has checked for active work.
func TransitionDispatch(ctx context.Context, task NotificationTask, prepare bool) (Result, error) {
	task.Dispatch = false
	task.ExistingOnly = true
	task.PrepareOnly = prepare
	return platformStartNotifications(ctx, task)
}

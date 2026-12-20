package mcp

import "net/http"

// The tools of the workspaces and tasks, each one REST operation.
func init() {
	number := Property{Type: Integer, Description: "The task's number.", Required: true}
	MustRegister(Tool{
		Name: "list_workspaces", Description: "List the team's workspaces.",
		InputSchema: Object(nil), Method: http.MethodGet, Path: "/workspaces",
	})
	MustRegister(Tool{
		Name: "get_workspace", Description: "Read a workspace by its id or name.",
		InputSchema: Object(map[string]Property{
			"ref": {Type: String, Description: "The workspace's id or name.", Required: true},
		}),
		Method: http.MethodGet, Path: "/workspaces/{ref}",
	})
	MustRegister(Tool{
		Name: "create_task", Description: "Create a task: an agent session on a branch of a workspace, started with the prompt.",
		InputSchema: Object(map[string]Property{
			"workspace":   {Type: String, Description: "The workspace's id or name.", Required: true},
			"agent":       {Type: String, Description: "The agent: claude-code or codex.", Required: true},
			"model":       {Type: String, Description: "The agent's model.", Required: true},
			"prompt":      {Type: String, Description: "The task's first prompt.", Required: true},
			"base_branch": {Type: String, Description: "The branch to start from; the workspace's default branch when absent."},
			"title":       {Type: String, Description: "The task's title; taken from the prompt when absent."},
		}),
		Method: http.MethodPost, Path: "/tasks",
	})
	MustRegister(Tool{
		Name: "list_tasks", Description: "List the caller's tasks.",
		InputSchema: Object(nil), Method: http.MethodGet, Path: "/tasks",
	})
	MustRegister(Tool{
		Name: "get_task", Description: "Read one of the caller's tasks.",
		InputSchema: Object(map[string]Property{"number": number}),
		Method:      http.MethodGet, Path: "/tasks/{number}",
	})
	MustRegister(Tool{
		Name: "read_transcript", Description: "Read a page of a task's transcript, after a sequence number.",
		InputSchema: Object(map[string]Property{
			"number": number,
			"after":  {Type: Integer, Description: "The sequence number to read after; 0 by default."},
			"limit":  {Type: Integer, Description: "At most this many events, 1 to 500; 200 by default."},
		}),
		Method: http.MethodGet, Path: "/tasks/{number}/transcript",
	})
	MustRegister(Tool{
		Name: "send_message", Description: "Send a message to a task's agent.",
		InputSchema: Object(map[string]Property{
			"number": number,
			"text":   {Type: String, Description: "The message.", Required: true},
			"mode":   {Type: String, Description: "queue (the default) or steer."},
		}),
		Method: http.MethodPost, Path: "/tasks/{number}/messages",
	})
	MustRegister(Tool{
		Name: "withdraw_message", Description: "Withdraw a message still queued for a task.",
		InputSchema: Object(map[string]Property{
			"number": number,
			"id":     {Type: String, Description: "The message's id.", Required: true},
		}),
		Method: http.MethodDelete, Path: "/tasks/{number}/messages/{id}",
	})
	MustRegister(Tool{
		Name: "archive_task", Description: "Archive a task: its session ends and its queued messages are cancelled.",
		InputSchema: Object(map[string]Property{"number": number}),
		Method:      http.MethodPost, Path: "/tasks/{number}/archive",
	})
}

// The tools of a task's check-ins and CI waits, after the tasks' own.
func init() {
	number := Property{Type: Integer, Description: "The task's number.", Required: true}
	MustRegister(Tool{
		Name: "schedule_checkin",
		Description: "Schedule a check-in: when it falls due, the task's agent is resumed with the message " +
			"\"Check-in: <note>\", the task woken if it is asleep. Give exactly one of at and in_minutes; " +
			"every_minutes (5 or more) repeats it until until, at most 7 days from now.",
		InputSchema: Object(map[string]Property{
			"number":        number,
			"at":            {Type: String, Description: "When it falls due, RFC 3339, at most 7 days ahead."},
			"in_minutes":    {Type: Integer, Description: "In how many minutes it falls due, at least 1."},
			"every_minutes": {Type: Integer, Description: "Repeat it every this many minutes, at least 5."},
			"until":         {Type: String, Description: "RFC 3339: the last time a repeating check-in may fall due; 7 days from now by default."},
			"note":          {Type: String, Description: "The note delivered, 1 to 2000 characters.", Required: true},
		}),
		Method: http.MethodPost, Path: "/tasks/{number}/checkins",
	})
	MustRegister(Tool{
		Name: "list_checkins", Description: "List a task's scheduled check-ins, by the time they fall due.",
		InputSchema: Object(map[string]Property{"number": number}),
		Method:      http.MethodGet, Path: "/tasks/{number}/checkins",
	})
	MustRegister(Tool{
		Name: "cancel_checkin", Description: "Cancel a scheduled check-in of a task; it is never delivered.",
		InputSchema: Object(map[string]Property{
			"number": number,
			"id":     {Type: Integer, Description: "The check-in's id.", Required: true},
		}),
		Method: http.MethodDelete, Path: "/tasks/{number}/checkins/{id}",
	})
	MustRegister(Tool{
		Name: "wait_for_ci",
		Description: "Wait for the CI of the commit a branch points at on the workspace's hub: the task's agent is " +
			"resumed with the result, or with a timeout notice after 60 minutes, the task woken if it is asleep. " +
			"A newer push to the branch replaces the wait.",
		InputSchema: Object(map[string]Property{
			"number": number,
			"ref":    {Type: String, Description: "The branch, such as outpost/<number>.", Required: true},
		}),
		Method: http.MethodPost, Path: "/tasks/{number}/ci-waits",
	})
}

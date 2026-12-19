package server

import "github.com/txsvc/apikit"

// Scopes are the permissions Outpost registers with apikit, so that personal
// access tokens can carry them.
var Scopes = []apikit.Permission{
	{Resource: "tasks", Action: "read"},
	{Resource: "tasks", Action: "drive"},
	{Resource: "items", Action: "read"},
	{Resource: "items", Action: "write"},
	{Resource: "decisions", Action: "answer"},
	{Resource: "workspaces", Action: "admin"},
	{Resource: "team", Action: "admin"},
	{Resource: "team", Action: "read"},
	{Resource: "me", Action: "manage"},
}

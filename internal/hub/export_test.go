package hub

import "time"

// SetTimeouts shortens the deadlines of calls to a hub for a test and
// returns the function that restores them.
func SetTimeouts(call, sync time.Duration) (restore func()) {
	oldCall, oldSync := callTimeout, syncTimeout
	callTimeout, syncTimeout = call, sync
	return func() { callTimeout, syncTimeout = oldCall, oldSync }
}

// SetLandTimeouts shortens the wait for a landing on Parley and its polls
// for a test and returns the function that restores them.
func SetLandTimeouts(land, poll time.Duration) (restore func()) {
	oldLand, oldPoll := landTimeout, landPoll
	landTimeout, landPoll = land, poll
	return func() { landTimeout, landPoll = oldLand, oldPoll }
}

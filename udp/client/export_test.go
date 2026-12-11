package client

import "testing"

// UseUpQNotificationBudget takes the whole process budget of Q-Block2
// notification records until the end of t.
func UseUpQNotificationBudget(t testing.TB) {
	qBlockRetainedNotificationMIDs.Add(qBlockMetadataLimit)
	t.Cleanup(func() { qBlockRetainedNotificationMIDs.Add(-qBlockMetadataLimit) })
}

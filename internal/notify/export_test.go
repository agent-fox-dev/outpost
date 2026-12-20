package notify

// SetAfterDue makes the worker call f once it has read the due deliveries
// of an attempt round, before it starts any of them.
func (w *Worker) SetAfterDue(f func()) { w.afterDue = f }

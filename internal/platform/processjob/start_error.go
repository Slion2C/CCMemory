package processjob

// NotCreatedError proves that startup failed before a worker was created.
// Failures after process creation must retain the conservative unknown state.
type NotCreatedError struct{ Err error }

func (e *NotCreatedError) Error() string { return e.Err.Error() }
func (e *NotCreatedError) Unwrap() error { return e.Err }

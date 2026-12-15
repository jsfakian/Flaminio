package csi

// The durable store is the lifecycle's state on Linux; other builds have no store.
var _ lifecycleState = (*stateStore)(nil)

// openLifecycleState opens the qualified session's durable store as the lifecycle's state.
func openLifecycleState(s *qualifiedSession) (lifecycleState, error) {
	st, err := openStateStore(s)
	if err != nil {
		return nil, err
	}
	return st, nil
}

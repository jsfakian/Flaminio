package kv

// Registered is the revision of key's registered TTL put.
func (e *Etcd) Registered(key string) (rev int64, ok bool) {
	reg, ok := e.registered(key)
	return reg.rev, ok
}

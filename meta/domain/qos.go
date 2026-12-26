package domain

import "fmt"

// minQoSBytes is the least nonzero byte rate and burst: the frontend's largest request.
const minQoSBytes = 1 << 20

// QoS is a volume's limits on client I/O, fixed at creation (docs/issues/75). A zero rate is
// unlimited; a zero burst on a limited rate is one second of it.
type QoS struct {
	IOPS           uint64 `json:"iops,omitempty"`
	BytesPerSecond uint64 `json:"bytes_per_second,omitempty"`
	BurstIOPS      uint64 `json:"burst_iops,omitempty"`
	BurstBytes     uint64 `json:"burst_bytes,omitempty"`
}

// Limited reports whether a rate is limited.
func (q QoS) Limited() bool {
	return q.IOPS != 0 || q.BytesPerSecond != 0
}

// Validate checks the policy. The data plane checks the same rule, with the same texts.
func (q QoS) Validate() error {
	switch {
	case q.IOPS == 0 && q.BurstIOPS != 0:
		return fmt.Errorf("%w: qos: burst_iops needs iops", ErrInvalid)
	case q.BytesPerSecond == 0 && q.BurstBytes != 0:
		return fmt.Errorf("%w: qos: burst_bytes needs bytes_per_second", ErrInvalid)
	case q.BytesPerSecond != 0 && q.BytesPerSecond < minQoSBytes:
		return fmt.Errorf("%w: qos: bytes_per_second must be 0 or at least %d", ErrInvalid, minQoSBytes)
	case q.BurstBytes != 0 && q.BurstBytes < minQoSBytes:
		return fmt.Errorf("%w: qos: burst_bytes must be 0 or at least %d", ErrInvalid, minQoSBytes)
	}
	return nil
}

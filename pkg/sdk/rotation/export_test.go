package rotation

// Rotator lets tests implement the rotation of a target.
type Rotator = rotations

// WithFake makes d run every target with r.
func WithFake(d *Driver, r Rotator) { d.fake = r }

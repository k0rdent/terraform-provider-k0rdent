package k0rdent

// WidenInt converts an optional wire count to int64 and preserves a nil value.
func WidenInt[T ~int | ~int32](count *T) *int64 {
	if count == nil {
		return nil
	}
	return new(int64(*count))
}

// Allocate infers the type of an optional wire field and allocates a new value.
func Allocate[T any](_ *T) *T { return new(T) }

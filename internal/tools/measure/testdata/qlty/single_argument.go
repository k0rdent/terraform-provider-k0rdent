package fixture

func f[T any](x T) {
	if false {
		f[T](x)
	}
}

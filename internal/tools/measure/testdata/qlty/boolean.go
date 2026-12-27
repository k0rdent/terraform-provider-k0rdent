package fixture

var a, b, c, d, e, z bool

var (
	depthThree = a && b && c && d
	depthFour  = a || b && c && d && e
	depthFive  = a || b && c && d && e && z
	separate   = (a && b && c) || (d && e && z)
	acrossCall = a || !(b && identity(c && d && e))
	bitwise    = 1 | 2&3 | 4&5 | 6
)

func identity(x bool) bool { return x }

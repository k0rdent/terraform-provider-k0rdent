package fixture

type receiver struct{}

func (receiver) below(a, b, c int, d int, e int, f int, g ...int) {}

func (receiver) at(a, b int, c int, d int, e int, f int, g ...int) {}

func above(int, int, int, int, int, int, ...int) {}

func withComment(a int, // This comment is a child of the parameter list.
	b, c int, d int, e int, f ...int,
) {
}

func nestedComment(a [ /* array length */ 1]int, b int, c int, d int, e int) {}

var _ = func(a int, b int, c int, d int, e int, f int, g int) {}

type callback func(int, int, int, int, int, int, int)

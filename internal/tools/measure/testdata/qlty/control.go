package fixture

func control(x any, ch <-chan int, values []int) {
outer:
	for _, n := range values {
		if n < 0 {
			continue outer
		} else if n == 0 {
			break outer
		} else {
			for i := 0; i < n; i++ {
				switch x.(type) {
				case int:
					select {
					case m := <-ch:
						func() {
							if m < i && n > 0 || m == 0 {
								single(m, n)
							} else {
								g(i, n)
							}
						}()
					default:
						goto done
					}
				case string:
					switch n {
					case 1:
						fallthrough
					case 2:
						if i < n || n == 0 {
							break
						}
					}
				case bool:
					if n > 1 {
						if i == 1 {
							continue outer
						}
					}
				}
			}
		}
	}
done:
	return
}

func single[T any](x T, n int) {
	if n > 0 {
		single[T](x, n-1)
	}
}

func g[T, U any](x T, y U) {
	if false {
		g[T, U](x, y)
		g(x, y)
	}
}

func ready(ch <-chan int) bool {
	select {
	case n := <-ch:
		if n > 0 && n < 10 {
			return true
		}
	}
	return false
}

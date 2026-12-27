package provider

func (w *ownedWorld) step() coreRun {
	w.t.Helper()
	w.p.forget()
	done := w.run()
	w.row = done.row
	return done
}

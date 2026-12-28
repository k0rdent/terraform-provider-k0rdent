package provider

import (
	"context"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// terraform is the model of Terraform, or the CLI.
type terraform interface {
	apply(ctx context.Context, row *coreRow) coreRun
	destroy(ctx context.Context, row *coreRow) coreRun
	refreshOnly(row *coreRow) coreRun
}

// run runs the cell's command.
func (w *ownedWorld) run() coreRun {
	w.t.Helper()
	var with terraform = w.core()
	if w.cli != "" {
		with = w.onTheCLI()
	}
	switch w.cell.Command {
	case ownership.Destroy, ownership.AdoptOnlyDestroy:
		return with.destroy(w.t.Context(), w.row)
	case ownership.Refresh:
		return with.refreshOnly(w.row)
	}
	return with.apply(w.t.Context(), w.row)
}

// sent names the writes the provider sent, in order.
func (w *ownedWorld) sent() string {
	var out []string
	for _, write := range w.p.sent() {
		method, path, _ := strings.Cut(write, " ")
		verb := map[string]string{"PATCH": "update", "DELETE": "delete"}[method]
		if method == "POST" {
			verb = path[strings.LastIndex(path, "/")+1:]
			switch path {
			case w.kind.collection:
				verb = "create"
			case w.path():
				verb = "bind"
			}
		}
		out = append(out, verb)
	}
	return strings.Join(out, ", ")
}

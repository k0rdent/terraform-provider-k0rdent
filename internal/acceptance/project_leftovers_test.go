package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

// Deleting a project keeps what it holds under its id, as the platform does,
// so a project created again with that id gets the objects back. The
// security group here stands in for one another workspace made: it carries a
// create token, as one a Terraform apply made does. The destroy refuses the
// project and names the group, and sends no DELETE. With the provider's
// delete_nonempty_projects set, the destroy names the group and deletes the
// project. The create again names it, and a create of the same id in the new
// project says the earlier project is a likely cause of its 409.
func TestAccProject_DestroyRefusesWhatItWouldLeaveAndTheNextCreateFindsIt(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const id, group = "acc-left-behind", "acc-left-group"
	groups := "/v1/regions/" + accRegion + "/projects/" + id + "/networking/security-groups"
	c := newCLIRun(t)
	project := fmt.Sprintf(`
resource %q "test" {
  id              = %q
  organization_id = %q
}
`, projectType, id, accOrg)
	c.write(project)
	c.must("apply", "-auto-approve")
	t.Cleanup(func() {
		// The group outlives the project, so this test has to delete it
		// itself, or a later run of it would find it in its new project.
		// A real API answers 409 while the group is still being made, and
		// takes its time to remove it after.
		var delay time.Duration
		if realAPI {
			delay = time.Second
		}
		testwait.Retry(context.WithoutCancel(t.Context()), 301, 0, func(attempt int) (bool, time.Duration) {
			status, body, err := callFake(http.MethodDelete, groups+"/"+group)
			if err == nil && status == http.StatusNotFound {
				return true, 0
			}
			// A read is what settles the fake's delete.
			if read, _, rerr := readFake(groups + "/" + group); rerr == nil && read == http.StatusNotFound {
				return true, 0
			}
			if attempt == 301 {
				t.Errorf("the group %s is still there after its delete, which last answered %d: %v %s", group, status, err, body)
			}
			return false, delay
		})
		c.write(project)
		c.must("destroy", "-auto-approve")
	})
	if err := postFake(groups, fmt.Sprintf(`{"id":%q,"tags":{%q:"0123456789abcdef0123456789abcdef"}}`,
		group, createTokenKey)); err != nil {
		t.Fatal(err)
	}

	out, ok := c.run("destroy", "-auto-approve")
	if ok {
		t.Fatalf("the destroy of a project still holding a group passed:\n%s", out)
	}
	mustSay(t, "the refused destroy", out, `Error: Project "`+id+`" still holds objects, so it wasn't deleted`,
		"security group `"+group+"`", "made outside this configuration", "gets those objects back", "quota",
		"`delete_nonempty_projects = true`")
	if status, body, err := readFake("/v1/regions/global/organizations/" + accOrg + "/projects/" + id); err != nil ||
		status != http.StatusOK || strings.Contains(string(body), `"deleting"`) {
		t.Fatalf("the refused destroy touched the project: %d %v %s", status, err, body)
	}

	c.write(fmt.Sprintf("provider %q {\n  delete_nonempty_projects = true\n}\n", provider.ProviderTypeName) + project)
	out = c.must("destroy", "-auto-approve")
	mustSay(t, "the destroy with the setting", out,
		`Warning: Project "`+id+`" still holds objects this destroy doesn't remove`,
		"security group `"+group+"`", "gets those objects back", "quota", "Destroy complete!")

	out = c.must("apply", "-auto-approve")
	mustSay(t, "the create again", out, `Warning: The new project "`+id+`" already holds objects`,
		"security group `"+group+"`", "earlier project with the same id", "Import the ones you want to manage")

	c.write(project + fmt.Sprintf(`
resource %q "taken" {
  id      = %q
  project = %s.test.id
`+denyIngress+`
}
`, securityGroupType, group, projectType))
	out, ok = c.run("apply", "-auto-approve")
	if ok {
		t.Fatalf("the create over the earlier project's group passed:\n%s", out)
	}
	mustSay(t, "the create over the group", out, "already exists", "A killed process or lost CI runner may have stopped an apply before it saved state.",
		"A recreated project may also list objects from the previous project.")
}

// A project and what its configuration puts in it come and go without a
// warning or an error: the destroy removes the group before the project, and
// a group still being deleted isn't counted, so the project holds nothing by
// the time it's checked.
func TestAccProject_WithOnlyItsOwnObjectsWarnsAboutNothing(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const id = "acc-quiet-project"
	c := newCLIRun(t)
	hideGeneratedProjects(t, c)
	c.write(fmt.Sprintf(`
resource %q "test" {
  id              = %q
  organization_id = %q
}

resource %q "test" {
  id      = "acc-quiet-group"
  project = %s.test.id
`+denyIngress+`
}
`, projectType, id, accOrg, securityGroupType, projectType))
	for _, args := range [][]string{{"apply", "-auto-approve"}, {"destroy", "-auto-approve"}} {
		out := c.must(args...)
		// Only the warning every run through dev_overrides prints is allowed.
		if strings.Count(out, "Warning:") > strings.Count(out, "Warning: Provider development overrides") {
			t.Errorf("%s warned:\n%s", args[0], out)
		}
	}
}

// hideGeneratedProjects renames the projects with a generated ID in the lists
// c reads. Tests that run at the same time create them in this organization,
// and a create there warns about each one.
func hideGeneratedProjects(t *testing.T, c *cliRun) {
	t.Helper()
	proxyClusterRequestsTo(t, c, endpoint, func(resp *http.Response) error {
		if resp.StatusCode != http.StatusOK || resp.Request.Method != http.MethodGet ||
			resp.Request.URL.Path != "/v1/regions/global/projects" {
			return nil
		}
		var page map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
			return err
		}
		projects, ok := page["projects"].([]any)
		if !ok {
			return fmt.Errorf("the project list has no projects array: %v", page["projects"])
		}
		for _, item := range projects {
			if row, ok := item.(map[string]any); ok {
				if id, ok := row["id"].(string); ok && strings.HasPrefix(id, "tf-") {
					row["id"] = "other-" + id
				}
			}
		}
		return rewriteResponse(resp, http.StatusOK, page)
	}, nil)
}

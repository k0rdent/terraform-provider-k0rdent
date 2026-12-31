package acceptance

import (
	"errors"
	"flag"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

var (
	attributeRecord       = flag.String("attribute-record", "", "write successful managed resource field checks")
	attributeObservations = map[string]struct{}{}
	attributeMu           sync.Mutex
)

func recordTestCheckResourceAttr(address, key, value string) resource.TestCheckFunc {
	return observeField(address, key, resource.TestCheckResourceAttr(address, key, value))
}

func recordTestCheckResourceAttrSet(address, key string) resource.TestCheckFunc {
	return observeField(address, key, resource.TestCheckResourceAttrSet(address, key))
}

func recordTestCheckResourceAttrWith(address, key string, check resource.CheckResourceAttrWithFunc) resource.TestCheckFunc {
	return observeField(address, key, resource.TestCheckResourceAttrWith(address, key, check))
}

func recordTestCheckResourceAttrPair(first, firstKey, second, secondKey string) resource.TestCheckFunc {
	check := resource.TestCheckResourceAttrPair(first, firstKey, second, secondKey)
	return observeField(first, firstKey, observeField(second, secondKey, check))
}

func observeField(address, key string, check resource.TestCheckFunc) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		if err := check(state); err != nil {
			return err
		}
		if *attributeRecord != "" {
			recordField(address, key)
		}
		return nil
	}
}

func recordField(address, key string) {
	kind, _, _ := strings.Cut(address, ".")
	if !strings.HasPrefix(kind, provider.ProviderTypeName+"_") {
		return
	}
	field, _, _ := strings.Cut(key, ".")
	attributeMu.Lock()
	defer attributeMu.Unlock()
	attributeObservations[kind+"\t"+field] = struct{}{}
}

func finishAttributeRecord(code int) error {
	path := *attributeRecord
	if path == "" || code != 0 {
		return nil
	}
	attributeMu.Lock()
	rows := slices.Sorted(maps.Keys(attributeObservations))
	attributeMu.Unlock()
	// Some shards may have no attribute assertions. The merged record still
	// has to pass attributeproof against the same baseline.
	if len(rows) == 0 && os.Getenv("TESTACC_SHARD") == "" {
		return errors.New("the acceptance suite recorded no managed resource attribute checks")
	}
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	var record []byte
	if len(rows) != 0 {
		record = []byte(strings.Join(rows, "\n") + "\n")
	}
	return root.WriteFile(filepath.Base(path), record, 0o600)
}

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestProductsOwnEveryTrackedFile(t *testing.T) {
	t.Parallel()
	tree, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	products, err := loadProducts(os.DirFS(tree), "")
	if err != nil {
		t.Fatal(err)
	}
	owners, err := ownership(tree, products)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkBuild(tree, runtime.Version(), owners); err != nil {
		t.Fatal(err)
	}
}

package main

import (
	"os"
	"path/filepath"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/publictext"
)

func loadPrivateWords(r *publictext.Rules, start string) error {
	list, ok := os.LookupEnv("PUBLIC_TEXT_PRIVATE_WORDS")
	if !ok {
		if path := os.Getenv("PUBLIC_TEXT_PRIVATE_WORDS_FILE"); path != "" {
			if !filepath.IsAbs(path) {
				path = filepath.Join(start, path)
			}
			data, err := readFile(path)
			if err != nil {
				return cantRun("can't read the file named by PUBLIC_TEXT_PRIVATE_WORDS_FILE")
			}
			list = string(data)
		}
	}
	_, err := r.LoadPrivateWords(list)
	return err
}

func readFile(path string) ([]byte, error) {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(filepath.Base(path))
}

package main

import "fmt"

func (v tagValidation) verifyTagSignature(repo, tag, commit string) error {
	id, err := v.tagObjectID(tag)
	if err != nil {
		return fmt.Errorf("can't read tag %s: %w", tag, err)
	}
	if id == commit {
		return fmt.Errorf("%s is a lightweight tag and has no tag signature", tag)
	}
	var object struct {
		SHA, Tag     string
		Object       struct{ Type, SHA string }
		Verification struct {
			Verified bool
			Reason   string
		}
	}
	if err := v.api(repo, "git/tags/"+id, false, &object); err != nil {
		return fmt.Errorf("can't check the signature of %s with GitHub: %w", tag, err)
	}
	if object.SHA != id || object.Tag != tag || object.Object.Type != "commit" || object.Object.SHA != commit {
		return fmt.Errorf("GitHub returned a different tag object for %s", tag)
	}
	if !object.Verification.Verified || object.Verification.Reason != "valid" {
		return fmt.Errorf("GitHub did not verify the signature of %s (%q)", tag, object.Verification.Reason)
	}
	return nil
}

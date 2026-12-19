---
page_title: "Why credentials come from the environment"
subcategory: "Getting started"
description: |-
  How the provider keeps secrets out of Terraform files and gives a pipeline its own identity.
---

# Why credentials come from the environment

Terraform can store sensitive configuration values in a saved plan.
The provider has no credential argument, so Terraform has no provider
credential to put in that file. The provider reads the credential from
the process environment when it configures the API client.

## The credential determines who acts

A service account has its own identity and roles, so a pipeline can keep
working after a team member leaves. Requests with an API key use the
identity of the person who created the key. A pipeline using that key can
break if the person's roles change or the person leaves. The provider warns
when it uses an API key.
The platform's audit log attributes calls to the authenticated identity.
With a service account, those calls appear under the pipeline's own identity.

## A run can outlast an access token

The provider exchanges the credential for an access token and renews it
before it expires. That lets a long cluster create continue past one
token's lifetime. A service account can have several active credentials
at once. The overlap lets a pipeline switch secrets without downtime.

Setup and rotation are covered in the [pipeline authentication guide](authentication.md).
The [credential reference](credential-reference.md) lists what the provider exposes.

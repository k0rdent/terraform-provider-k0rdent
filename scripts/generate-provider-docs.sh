#!/usr/bin/env bash
set -euo pipefail

tfplugindocs="${1:?usage: generate-provider-docs.sh <tfplugindocs-path>}"
provider_name="${PROVIDER_NAME:?PROVIDER_NAME must be set}"
tf_bin="${TF_BIN:-terraform}"
registry_host="${TF_REGISTRY_HOST:-registry.terraform.io}"
version="0.0.1"
os="$(go env GOOS)"
arch="$(go env GOARCH)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/provider-docs.XXXXXX")"
chmod 700 "$tmp"
trap 'rm -rf "$tmp"' EXIT

if ! tf_path="$(command -v "$tf_bin")"; then
  echo "provider docs: Terraform CLI '$tf_bin' is not on PATH" >&2
  exit 1
fi
case "$tf_path" in
  /*) ;;
  *) tf_path="$PWD/$tf_path" ;;
esac

plugin_dir="$tmp/plugins/$registry_host/hashicorp/$provider_name/$version/${os}_${arch}"
mkdir -p "$plugin_dir"
go build -o "$plugin_dir/terraform-provider-${provider_name}_v${version}" .

cat > "$tmp/provider.tf" <<EOF
terraform {
  required_providers {
    $provider_name = {
      source = "$registry_host/hashicorp/$provider_name"
    }
  }
}

provider "$provider_name" {
}
EOF

(
  cd "$tmp"
  "$tf_path" init -plugin-dir=./plugins -input=false -no-color >/dev/null
  "$tf_path" providers schema -json > providers-schema.json
)

sed "s#${registry_host}/hashicorp/#registry.terraform.io/hashicorp/#g" \
  "$tmp/providers-schema.json" > "$tmp/rendered-providers-schema.json"

schema_args=(--provider-name "$provider_name"
  --providers-schema "$tmp/rendered-providers-schema.json")
go run ./internal/tools/docsections -tfplugindocs "$tfplugindocs" -- "${schema_args[@]}" --rendered-provider-name "$provider_name"
go run ./internal/tools/docsections -docs docs
"$tfplugindocs" validate "${schema_args[@]}" --allowed-guide-subcategories "Getting started,Operations,Reference,Releases,Walkthroughs"

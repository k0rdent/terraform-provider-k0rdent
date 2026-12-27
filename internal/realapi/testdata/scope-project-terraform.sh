#!/bin/sh
printf '%s\n' "$1" >> calls
case "$1" in
  apply)
    touch project
    [ "$LOSE_STATE" != 1 ] || exit 1
    touch terraform.tfstate
    ;;
  import) touch imported terraform.tfstate ;;
  state) [ ! -f terraform.tfstate ] || printf '%s\n' "${STATE_ADDRESSES:-k0rdent_project.scope}" ;;
  destroy)
    [ "$KEEP_PROJECT" = 1 ] || mv project destroyed-project
    mv terraform.tfstate destroyed-state
    ;;
  *) exit 2 ;;
esac

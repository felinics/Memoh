# shellcheck shell=bash
# Slot selection for `.worktree.env`, shared by worktree:env tasks.
# Intentionally non-executable so mise does not register this file as a task.
# Callers define `render_worktree_env <slot> <project>`, which prints the file.

worktree_env_ports() {
  sed -nE 's/^DEV_[A-Z0-9_]+_PORT=([0-9]+)$/\1/p'
}

worktree_slot_free() {
  local port host
  for port in $(render_worktree_env "$1" unused | worktree_env_ports); do
    if grep -qx "${port}" <<< "$2"; then return 1; fi
    for host in 127.0.0.1 ::1; do
      if (exec 3<>"/dev/tcp/${host}/${port}") 2>/dev/null; then return 1; fi
    done
  done
}

generate_worktree_env() {
  local root hash slug old_project="" old_slot slot project claimed step
  root="$(pwd -P)"
  hash="$(printf '%s' "${root}" | cksum | awk '{print $1}')"
  if [ -f .worktree.env ]; then
    old_project="$(sed -nE 's/^COMPOSE_PROJECT_NAME=(memoh-wt-.*-s[0-9]+)$/\1/p' .worktree.env)"
  fi
  old_slot="${old_project##*-s}"
  slot="${SLOT:-${old_slot}}"

  if [ -z "${slot}" ]; then
    claimed="$(git worktree list --porcelain 2>/dev/null | sed -n 's/^worktree //p' | while IFS= read -r worktree; do
      cat "${worktree}/.worktree.env" "${worktree}/oss/.worktree.env" 2>/dev/null || true
    done | worktree_env_ports || true)"
    for ((step = 0; step < 29; step++)); do
      slot="$(((hash + step) % 29 + 1))"
      if worktree_slot_free "${slot}" "${claimed}"; then break; fi
      slot=""
    done
    if [ -z "${slot}" ]; then
      echo "worktree:env: no free slot between 1 and 29" >&2
      exit 1
    fi
  fi
  if ! [[ "${slot}" =~ ^([0-9]|[12][0-9])$ ]]; then
    echo "worktree:env: SLOT must be an integer between 0 and 29 (got '${slot}')" >&2
    exit 1
  fi

  # The path hash keeps same-named worktrees from sharing Compose data.
  slug="$(basename "${root}" | tr '[:upper:]' '[:lower:]' | sed -E 's/[^a-z0-9]+/-/g; s/^-+//; s/-+$//')"
  project="memoh-wt-${slug:-default}-$(printf '%08x' "${hash}")-s${slot}"
  if [ "${slot}" = "${old_slot}" ]; then project="${old_project}"; fi
  render_worktree_env "${slot}" "${project}" > .worktree.env
  echo "Wrote .worktree.env (project=${project}, slot=${slot})"
}

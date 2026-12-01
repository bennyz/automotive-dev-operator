# shellcheck shell=bash

builder_cache_tag() {
  local image="$1" distro="$2" arch="$3" image_hash defs_hash
  shift 3
  image_hash=$(printf '%s' "$image" | sha256sum | cut -c1-8)
  # Keep the default tag compatible with sealed operations' fallback lookup.
  if [ "$#" -eq 0 ]; then
    printf '%s-%s-%s' "$distro" "$arch" "$image_hash"
  else
    # Preserve argument boundaries and ordering, including repeated definitions.
    defs_hash=$(printf '%s\0' "$@" | sha256sum | cut -c1-16)
    printf '%s-%s-%s-%s' "$distro" "$arch" "$image_hash" "$defs_hash"
  fi
}

builder_digest_ref() {
  local ref="$1" digest="$2"
  if [[ ! "$digest" =~ ^sha256:[a-f0-9]{64}$ ]]; then
    echo "ERROR: invalid builder image digest: $digest" >&2
    return 1
  fi
  ref="${ref%%@*}"
  local name="${ref##*/}"
  if [[ "$ref" == */* ]]; then
    printf '%s@%s' "${ref%/*}/${name%%:*}" "$digest"
  else
    printf '%s@%s' "${name%%:*}" "$digest"
  fi
}

builder_local_digest() {
  local image="$1" digest
  if ! digest=$(skopeo inspect --format '{{.Digest}}' "containers-storage:$image"); then
    echo "ERROR: could not inspect local builder: $image" >&2
    return 1
  fi
  if [ -z "$digest" ]; then
    echo "ERROR: local builder has no manifest digest: $image" >&2
    return 1
  fi
  printf '%s' "$digest"
}

builder_node_cache_dir() {
  local ref="$1" digest hex
  [ "${SHARED_CACHE_ACTIVE:-false}" = "true" ] || return 1
  [ -n "${SHARED_BUILDERS_CACHE:-}" ] || return 1
  [[ "$ref" == *@sha256:* ]] || return 1
  digest="${ref##*@}"
  hex="${digest#sha256:}"
  [[ "$hex" =~ ^[a-f0-9]{64}$ ]] || return 1
  printf '%s/%s' "$SHARED_BUILDERS_CACHE" "$hex"
}

save_builder_to_node_cache() {
  local ref="$1" local_image="$2" cache_dir tmp_dir
  cache_dir=$(builder_node_cache_dir "$ref") || return 0
  [ ! -f "$cache_dir/manifest.json" ] || return 0
  mkdir -p "$SHARED_BUILDERS_CACHE" 2>/dev/null || return 0
  tmp_dir=$(mktemp -d "${SHARED_BUILDERS_CACHE}/.tmp-XXXXXX" 2>/dev/null) || return 0
  if skopeo copy --dest-decompress "containers-storage:$local_image" "dir:$tmp_dir" >/dev/null 2>&1; then
    touch "$tmp_dir/.last-used" 2>/dev/null || true
    if ! mv -T "$tmp_dir" "$cache_dir" 2>/dev/null; then
      rm -rf "$tmp_dir"
    fi
    # Keep at most 4 most recently used builder images per architecture.
    python3 - "$SHARED_BUILDERS_CACHE" 4 <<'PYEOF' 2>/dev/null || true
import os, shutil, sys
root, keep = sys.argv[1], int(sys.argv[2])
entries = []
for name in os.listdir(root):
    if name.startswith("."):
        continue
    path = os.path.join(root, name)
    if not os.path.isdir(path):
        continue
    marker = os.path.join(path, ".last-used")
    mtime = os.path.getmtime(marker) if os.path.exists(marker) else os.path.getmtime(path)
    entries.append((mtime, path))
entries.sort(reverse=True)
for _, path in entries[keep:]:
    shutil.rmtree(path, ignore_errors=True)
PYEOF
  else
    rm -rf "$tmp_dir"
  fi
}

load_builder_from_node_cache() {
  local ref="$1" local_image="$2" cache_dir
  cache_dir=$(builder_node_cache_dir "$ref") || return 1
  [ -f "$cache_dir/manifest.json" ] || return 1
  echo "Loading builder image from node cache: $ref"
  if skopeo copy "dir:$cache_dir" "containers-storage:$local_image"; then
    touch "$cache_dir/.last-used" 2>/dev/null || true
    return 0
  fi
  echo "WARNING: failed to load builder from node cache; falling back to registry: $ref" >&2
  return 1
}

# Prepares and pins BUILDER_IMAGE in the registry; callers pull it when needed.
# Compare local digests separately: registry copies may convert manifest formats.
refresh_builder_image() {
  local target="$1" local_image="$2" auth_file="$3"
  shift 3
  local cached_digest="" old_local_digest="" new_local_digest pinned_ref digest_file
  local cache_policy="${BUILDER_CACHE_POLICY:-validate}"
  local -a freshness_args=(--if-needed)
  # shellcheck disable=SC2034
  BUILDER_LOCAL_READY=false

  case "$cache_policy" in
    validate|reuse) ;;
    *) echo "ERROR: invalid builder cache policy: $cache_policy (expected validate or reuse)" >&2; return 1 ;;
  esac

  if [ "$REBUILD_BUILDER" = "true" ]; then
    echo "Rebuild requested, skipping builder cache check"
    freshness_args=()
  elif cached_digest=$(skopeo inspect "${SKOPEO_INSPECT_TLS_ARGS[@]}" \
    --authfile="$auth_file" --format '{{.Digest}}' "docker://$target" 2>/dev/null); then
    pinned_ref=$(builder_digest_ref "$target" "$cached_digest") || return 1
    echo "Checking cached builder: $pinned_ref"
    # Pin before any pull so cache expiry cannot remove the inspected digest.
    if ! pin_builder_image "$pinned_ref" "$auth_file"; then
      echo "WARNING: cached builder is unavailable; rebuilding: $pinned_ref" >&2
      cached_digest=""
      freshness_args=()
    elif [ "$cache_policy" != reuse ]; then
      if load_builder_from_node_cache "$pinned_ref" "$local_image"; then
        old_local_digest=$(builder_local_digest "$local_image") || return 1
      elif skopeo copy "${SKOPEO_COPY_TLS_ARGS[@]}" --authfile="$auth_file" \
        "docker://$pinned_ref" "containers-storage:$local_image"; then
        save_builder_to_node_cache "$pinned_ref" "$local_image"
        old_local_digest=$(builder_local_digest "$local_image") || return 1
      else
        echo "WARNING: cached builder is unavailable; rebuilding: $pinned_ref" >&2
        cached_digest=""
        # A failed copy can leave an older local image behind.
        freshness_args=()
      fi
    fi
    if [ "$cache_policy" = reuse ] && [ -n "$cached_digest" ]; then
      echo "Reusing cached builder without checking package freshness: $pinned_ref"
      BUILDER_IMAGE="$pinned_ref"
      return 0
    fi
  else
    cached_digest=""
    echo "No cached builder available: $target"
  fi

  aib --verbose build-builder "${freshness_args[@]}" "$@" "$local_image" || {
    echo "ERROR: builder preparation failed: $local_image" >&2
    return 1
  }
  new_local_digest=$(builder_local_digest "$local_image") || return 1

  if [ -n "$cached_digest" ] && [ "$old_local_digest" = "$new_local_digest" ]; then
    echo "Builder is up to date"
    BUILDER_IMAGE=$(builder_digest_ref "$target" "$cached_digest") || return 1
    # The pinned registry digest was already loaded into local storage and did not change.
    # shellcheck disable=SC2034
    BUILDER_LOCAL_READY=true
    return 0
  fi

  digest_file=$(mktemp /tmp/builder-push-digest.XXXXXX) || {
    echo "ERROR: could not create builder push digest file" >&2
    return 1
  }
  echo "Pushing updated builder: $target"
  if ! skopeo copy "${SKOPEO_COPY_TLS_ARGS[@]}" --authfile="$auth_file" --digestfile "$digest_file" \
    "containers-storage:$local_image" "docker://$target"; then
    rm -f "$digest_file"
    echo "ERROR: could not push updated builder: $target" >&2
    return 1
  fi
  cached_digest=$(cat "$digest_file")
  rm -f "$digest_file"
  pinned_ref=$(builder_digest_ref "$target" "$cached_digest") || return 1

  pin_builder_image "$pinned_ref" "$auth_file" || return 1
  # Consumed by the task script prepended alongside this helper.
  # shellcheck disable=SC2034
  BUILDER_IMAGE="$pinned_ref"
}

# Keep the recorded digest pullable after its cache tag changes or expires.
pin_builder_image() {
  local ref="$1" auth_file="$2" digest pin_ref
  digest="${ref##*@}"
  builder_digest_ref "$ref" "$digest" >/dev/null || return 1
  pin_ref="${ref%@*}:pin-${digest#sha256:}"
  echo "Pinning builder for published artifacts: $pin_ref"
  skopeo copy "${SKOPEO_COPY_TLS_ARGS[@]}" --authfile="$auth_file" --preserve-digests \
    "docker://$ref" "docker://$pin_ref" || {
    echo "ERROR: could not pin builder: $ref" >&2
    return 1
  }
}

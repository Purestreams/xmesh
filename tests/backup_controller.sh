#!/bin/sh
set -eu

test_dir=$(mktemp -d)
trap 'rm -rf "$test_dir"' EXIT HUP INT TERM
mkdir -p "$test_dir/install/config" "$test_dir/install/data" "$test_dir/bin" "$test_dir/restored"
printf '{"config":true}\n' >"$test_dir/install/config/controller.json"
printf '{"generation":1}\n' >"$test_dir/install/data/controller-state.json"

# Simulate the Controller's atomic state replacement precisely after the archive
# is created, before verification. The old comparison to live state fails here.
real_tar=$(command -v tar)
cat >"$test_dir/bin/tar" <<'EOF'
#!/bin/sh
set -eu
"$REAL_TAR" "$@"
case " ${DISABLE_REPLACE:-false} $* " in
  *' false '*' -czf '*)
    printf '{"generation":2}\n' >"$TEST_INSTALL/data/next-state"
    mv "$TEST_INSTALL/data/next-state" "$TEST_INSTALL/data/controller-state.json"
    ;;
esac
EOF
chmod 755 "$test_dir/bin/tar"
export REAL_TAR="$real_tar" TEST_INSTALL="$test_dir/install"
PATH="$test_dir/bin:$PATH"; export PATH
sh scripts/backup-controller.sh "$test_dir/install" "$test_dir/backups"
set -- "$test_dir"/backups/*.tar.gz
test "$#" -eq 1 && test -f "$1"
(cd "$test_dir/backups" && sha256sum -c "$(basename "$1").sha256")
tar -xzf "$1" -C "$test_dir/restored"
grep -qx '{"generation":1}' "$test_dir/restored/data/controller-state.json"
grep -qx '{"generation":2}' "$test_dir/install/data/controller-state.json"
cmp "$test_dir/install/config/controller.json" "$test_dir/restored/config/controller.json"

# A missing state remains supported; the archive must not invent one.
rm "$test_dir/install/data/controller-state.json"
DISABLE_REPLACE=true sh scripts/backup-controller.sh "$test_dir/install" "$test_dir/no-state"
set -- "$test_dir"/no-state/*.tar.gz
mkdir "$test_dir/no-state-restored"
"$real_tar" -xzf "$1" -C "$test_dir/no-state-restored"
test ! -e "$test_dir/no-state-restored/data/controller-state.json"

# Run real backups while another process repeatedly replaces the state file.
printf '{"generation":1}\n' >"$test_dir/install/data/controller-state.json"
(
  i=0
  while [ "$i" -lt 500 ]; do
    printf '{"generation":%s}\n' "$i" >"$test_dir/install/data/next-state"
    mv "$test_dir/install/data/next-state" "$test_dir/install/data/controller-state.json"
    i=$((i + 1))
  done
) &
writer=$!
trap 'kill "$writer" 2>/dev/null || true; rm -rf "$test_dir"' EXIT HUP INT TERM
i=0
while [ "$i" -lt 5 ]; do
  DISABLE_REPLACE=true sh scripts/backup-controller.sh "$test_dir/install" "$test_dir/concurrent-$i"
  set -- "$test_dir"/concurrent-"$i"/*.tar.gz
  mkdir "$test_dir/restored-$i"
  "$real_tar" -xzf "$1" -C "$test_dir/restored-$i"
  grep -Eq '^\{"generation":[0-9]+\}$' "$test_dir/restored-$i/data/controller-state.json"
  (cd "$test_dir/concurrent-$i" && sha256sum -c "$(basename "$1").sha256")
  i=$((i + 1))
done
wait "$writer"
trap 'rm -rf "$test_dir"' EXIT HUP INT TERM

# If extraction fails, no unverified archive or checksum may be retained.
cat >"$test_dir/bin/tar" <<'EOF'
#!/bin/sh
case " $* " in *' -xzf '*) exit 1;; esac
exec "$REAL_TAR" "$@"
EOF
if sh scripts/backup-controller.sh "$test_dir/install" "$test_dir/failed" >"$test_dir/failure.log" 2>&1; then
  echo 'backup unexpectedly succeeded after extraction failure' >&2
  exit 1
fi
set -- "$test_dir"/failed/*
test ! -e "$1"
echo 'Controller backup snapshot verification: PASS'

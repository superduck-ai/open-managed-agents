set -eu
pid1_exe=""; pid1_exe_loaded=0
load_pid1_exe() {
  if [ "$pid1_exe_loaded" = "0" ]; then
    pid1_exe=$(readlink -f __POOL_PROC__/1/exe 2>/dev/null || true)
    pid1_exe_loaded=1
  fi
}
list_non_self_pids() {
  keep_pids=" 1 "; cur=$$
  while [ -n "$cur" ] && [ "$cur" -gt 1 ]; do
    case "$keep_pids" in *" $cur "*) break ;; esac
    keep_pids="$keep_pids$cur "
    IFS= read -r stat_line < "__POOL_PROC__/$cur/stat" 2>/dev/null || break
    rest=${stat_line##*') '}; set -- $rest; cur=${2:-0}
  done
  non_self_pids=""
  for d in __POOL_PROC__/[0-9]*; do
    [ -d "$d" ] || continue
    p=${d#__POOL_PROC__/}
    case "$keep_pids" in *" $p "*) continue ;; esac
    IFS= read -r stat_line < "$d/stat" 2>/dev/null || continue
    rest=${stat_line##*') '}; set -- $rest; pp=${2:-0}
    [ "$pp" = "2" ] || [ "$p" = "2" ] || [ "$pp" = "$$" ] && continue
    non_self_pids="$non_self_pids $p"
  done
}
wait_pids_gone() {
  pids="$1"; tries="$2"; n=0; total=$((15 + tries))
  while [ "$n" -lt "$total" ]; do
    n=$((n+1))
    if [ "$n" -gt 15 ]; then if [ "$n" -le 40 ]; then sleep 0.002; else sleep 0.01; fi; fi
    alive=""
    for p in $pids; do [ -d "__POOL_PROC__/$p" ] && alive="$alive $p"; done
    [ -n "$alive" ] || return 0; pids="$alive"
  done
  return 1
}
list_non_self_pids; cached_em_pids=""; cached_rclone_pids=""; cached_stray_pids=""
for pid in $non_self_pids; do
  [ -e "__POOL_PROC__/$pid" ] || continue
  exe=$(readlink -f "__POOL_PROC__/$pid/exe" 2>/dev/null || true)
  [ -n "$exe" ] || exe=$(tr '\0' ' ' < "__POOL_PROC__/$pid/cmdline" 2>/dev/null | awk '{print $1}' || true)
  case "$exe" in
    */environment-manager*) cached_em_pids="$cached_em_pids $pid" ;;
    /opt/rclone/rclone-filestore*) cached_rclone_pids="$cached_rclone_pids $pid" ;;
    /usr/local/bin/envd*) ;;
    *) load_pid1_exe; [ -n "$pid1_exe" ] && [ "$exe" = "$pid1_exe" ] && continue; cached_stray_pids="$cached_stray_pids $pid" ;;
  esac
done
stop_pids_by_exe() {
  case "$1" in '*/environment-manager*') pids="$cached_em_pids" ;; '/opt/rclone/rclone-filestore*') pids="$cached_rclone_pids" ;; *) pids="" ;; esac
  [ -n "$pids" ] || return 0
  kill -TERM $pids 2>/dev/null || true
  wait_pids_gone "$pids" "$3" && return 0
  [ "$2" = "1" ] && { kill -KILL $pids 2>/dev/null || true; wait_pids_gone "$pids" 100 && return 0; }
  return 1
}
stop_pids_by_exe '*/environment-manager*' 1 0 || exit 11
list_stray_pids() {
  load_pid1_exe; list_non_self_pids
  for pid in $non_self_pids; do
    [ -e "__POOL_PROC__/$pid" ] || continue
    exe=$(readlink -f "__POOL_PROC__/$pid/exe" 2>/dev/null || true)
    [ -n "$pid1_exe" ] && [ "$exe" = "$pid1_exe" ] && continue
    case "$exe" in /opt/rclone/rclone-filestore*|/usr/local/bin/envd*) continue ;; esac
    printf '%s\n' "$pid"
  done
}
if [ -n "$cached_stray_pids" ]; then
  kill -TERM $cached_stray_pids 2>/dev/null || true
  if ! wait_pids_gone "$cached_stray_pids" 1; then kill -KILL $cached_stray_pids 2>/dev/null || true; wait_pids_gone "$cached_stray_pids" 50 || true; fi
fi
[ -z "$(list_stray_pids)" ] || exit 12
read_mountinfo() {
  [ -r __POOL_MOUNTINFO__ ] || return 1
  awk '
    NF == 0 { exit 1 }
    {
      if (NF < 10) exit 1
      if ($1 !~ /^[0-9]+$/ || $2 !~ /^[0-9]+$/ || $3 !~ /^[0-9]+:[0-9]+$/) exit 1
      if ($4 == "" || $5 == "" || $6 == "") exit 1
      sep = 0
      for (i = 7; i <= NF; i++) {
        if ($i == "-") { sep = i; break }
      }
      if (sep == 0 || NF < sep + 3) exit 1
      fstype = $(sep + 1)
      source = $(sep + 2)
      super_opts = $(sep + 3)
      if (fstype == "" || source == "" || super_opts == "") exit 1
      count++
      printf "%s\t%s\t%s\n", $5, fstype, $6
    }
    END { if (count < 1) exit 1 }
  ' __POOL_MOUNTINFO__
}
tab=$(printf '\t')
sync_writable_mounts() {
  _rows=$(read_mountinfo) || return 1
  [ -n "$_rows" ] || return 1
  _rc=0
  _tmp=$(mktemp) || return 1
  printf '%s\n' "$_rows" > "$_tmp" || { rm -f -- "$_tmp"; return 1; }
  while IFS="$tab" read -r mp fstype opts; do
    [ -n "$mp" ] || { _rc=1; break; }
    case "$fstype" in
      fuse.rclone*)
        case ",$opts," in *,ro,*) ;; *) sync -f "$mp" || { _rc=1; break; } ;; esac
        ;;
    esac
  done < "$_tmp"
  rm -f -- "$_tmp"
  return "$_rc"
}
sync_writable_mounts || exit 19
unmount_once() { target="$1"; umount "$target" 2>/dev/null || fusermount3 -u "$target" 2>/dev/null || fusermount -u "$target" 2>/dev/null; }
unmount_strict() {
  target="$1"; u=0
  while [ "$u" -lt 200 ]; do
    u=$((u+1)); unmount_once "$target" && return 0; ! mountpoint -q "$target" 2>/dev/null && return 0
    if [ "$u" -le 100 ]; then sleep 0.002; else sleep 0.01; fi
  done
  printf 'unmount_strict failed: %s\n' "$target" >&2; return 1
}
rclone_mounts() {
  _rows=$(read_mountinfo) || return 1
  [ -n "$_rows" ] || return 1
  _tmp=$(mktemp) || return 1
  printf '%s\n' "$_rows" > "$_tmp" || { rm -f -- "$_tmp"; return 1; }
  while IFS="$tab" read -r mp fstype _; do
    [ -n "$mp" ] || { rm -f -- "$_tmp"; return 1; }
    case "$fstype" in fuse.rclone*) printf '%s\n' "$mp" ;; esac
  done < "$_tmp"
  rm -f -- "$_tmp"
}
has_rclone_mount() {
  _list=$(rclone_mounts) || exit 19
  [ -n "$_list" ]
}
_rclone_list=$(rclone_mounts) || exit 19
if [ -n "$_rclone_list" ]; then
  _tmp_um=$(mktemp) || exit 19
  printf '%s\n' "$_rclone_list" > "$_tmp_um" || { rm -f -- "$_tmp_um"; exit 19; }
  set --
  while IFS= read -r mp; do [ -n "$mp" ] && set -- "$@" "$mp"; done < "$_tmp_um"
  if [ "$#" -gt 0 ] && ! umount "$@" 2>/dev/null; then
    while IFS= read -r mp; do
      [ -n "$mp" ] || continue
      unmount_strict "$mp" || { rm -f -- "$_tmp_um"; exit 13; }
    done < "$_tmp_um"
  fi
  rm -f -- "$_tmp_um"
fi
if has_rclone_mount; then
  _rclone_list=$(rclone_mounts) || exit 19
  _tmp_um=$(mktemp) || exit 19
  printf '%s\n' "$_rclone_list" > "$_tmp_um" || { rm -f -- "$_tmp_um"; exit 19; }
  while IFS= read -r mp; do
    [ -n "$mp" ] || continue
    unmount_strict "$mp" || { rm -f -- "$_tmp_um"; exit 14; }
  done < "$_tmp_um"
  rm -f -- "$_tmp_um"
  has_rclone_mount && exit 16
fi
stop_pids_by_exe '/opt/rclone/rclone-filestore*' 0 1000 || exit 15
mountpoint -q __POOL_ROOT__/mnt/memory 2>/dev/null && { unmount_strict __POOL_ROOT__/mnt/memory || exit 18; }
verify_cleanup_roots_safe() {
  for p in __POOL_ROOT__/root __POOL_ROOT__/root/.claude __POOL_ROOT__/root/.claude/skills __POOL_ROOT__/tmp __POOL_ROOT__/home/user __POOL_ROOT__/home/user/.local __POOL_ROOT__/home/user/.local/share __POOL_ROOT__/home/user/.local/share/oma __POOL_ROOT__/var/tmp __POOL_ROOT__/dev/shm __POOL_ROOT__/workspace __POOL_ROOT__/mnt/memory __POOL_ROOT__/mnt/session __POOL_ROOT__/mnt/user-data __POOL_ROOT__/mnt/transcripts __POOL_ROOT__/run/ccr; do
    [ ! -L "$p" ] || exit 20
  done
  _rows=$(read_mountinfo) || exit 19
  [ -n "$_rows" ] || exit 19
  _tmp_mi=$(mktemp) || exit 19
  printf '%s\n' "$_rows" > "$_tmp_mi" || { rm -f -- "$_tmp_mi"; exit 19; }
  py_ro=0
  _seen=0
  while IFS="$tab" read -r mp fstype opts; do
    [ -n "$mp" ] || { rm -f -- "$_tmp_mi"; exit 19; }
    _seen=1
    if [ "$mp" = "__POOL_READONLY_PYTHON__" ]; then
      case ",$opts," in
        *,ro,*) py_ro=1; continue ;;
        *) rm -f -- "$_tmp_mi"; exit 17 ;;
      esac
    fi
    if [ "$mp" = "__POOL_ROOT__/dev/shm" ]; then
      if [ "$fstype" = "tmpfs" ]; then continue; fi
      rm -f -- "$_tmp_mi"; exit 19
    fi
    case "$mp" in
      __POOL_ROOT__/dev/shm/*) rm -f -- "$_tmp_mi"; exit 19 ;;
    esac
    for r in __POOL_ROOT__/root __POOL_ROOT__/tmp __POOL_ROOT__/home/user __POOL_ROOT__/var/tmp __POOL_ROOT__/workspace __POOL_ROOT__/mnt/memory __POOL_ROOT__/mnt/session __POOL_ROOT__/mnt/user-data __POOL_ROOT__/mnt/transcripts __POOL_ROOT__/run/ccr; do
      if [ "$mp" = "$r" ]; then rm -f -- "$_tmp_mi"; exit 19; fi
      case "$mp" in
        "$r"/*) rm -f -- "$_tmp_mi"; exit 19 ;;
      esac
    done
  done < "$_tmp_mi"
  rm -f -- "$_tmp_mi"
  [ "$_seen" = "1" ] || exit 19
  if [ -d __POOL_READONLY_PYTHON__ ] && [ "$py_ro" != "1" ]; then
    exit 17
  fi
}
verify_cleanup_roots_safe
clean_dir() {
  d="$1"; s1="${2:-}"; s2="${3:-}"
  [ ! -L "$d" ] || exit 20
  [ -d "$d" ] || return 0
  for item in "$d"/* "$d"/.[!.]* "$d"/..?*; do
    [ -e "$item" ] || [ -L "$item" ] || continue
    n=${item##*/}
    [ "$n" = "$s1" ] || [ "$n" = "$s2" ] && continue
    rm -rf -- "$item"
  done
}
rm -rf -- __POOL_ROOT__/tmp/rclone-mounts __POOL_ROOT__/tmp/rclone-mount-config.json __POOL_ROOT__/mnt/memory __POOL_ROOT__/mnt/session __POOL_ROOT__/mnt/user-data __POOL_ROOT__/mnt/transcripts __POOL_ROOT__/run/ccr
clean_dir __POOL_ROOT__/root .claude
clean_dir __POOL_ROOT__/root/.claude skills
clean_dir __POOL_ROOT__/root/.claude/skills
clean_dir __POOL_ROOT__/tmp
clean_dir __POOL_ROOT__/home/user .local
if [ "$py_ro" = "1" ]; then
  clean_dir __POOL_ROOT__/home/user/.local share
  clean_dir __POOL_ROOT__/home/user/.local/share oma
  clean_dir __POOL_ROOT__/home/user/.local/share/oma python
elif [ -d __POOL_ROOT__/home/user/.local ]; then
  rm -rf __POOL_ROOT__/home/user/.local
fi
clean_dir __POOL_ROOT__/var/tmp
clean_dir __POOL_ROOT__/dev/shm
clean_dir __POOL_ROOT__/workspace
[ -d __POOL_ROOT__/home/user ] && [ -d __POOL_ROOT__/tmp ] && [ -d __POOL_ROOT__/var/tmp ] && [ -d __POOL_ROOT__/dev/shm ] && [ -d __POOL_ROOT__/root/.claude/skills ] || mkdir -p __POOL_ROOT__/home/user __POOL_ROOT__/tmp __POOL_ROOT__/var/tmp __POOL_ROOT__/dev/shm __POOL_ROOT__/root/.claude/skills
for item in __POOL_ROOT__/root/* __POOL_ROOT__/root/.[!.]* __POOL_ROOT__/root/..?*; do
  [ -e "$item" ] || [ -L "$item" ] || continue
  [ "${item##*/}" = ".claude" ] || exit 17
done
__POOL_BASELINE_FUNCS__
[ -f __POOL_BASELINE_FILE__ ] || exit 17
IFS= read -r expected < __POOL_BASELINE_FILE__ || exit 17
is_valid_sha256 "$expected" || exit 17
actual=$(pool_compute_baseline_digest) || exit 17
is_valid_sha256 "$actual" || exit 17
[ "$actual" = "$expected" ] || exit 17

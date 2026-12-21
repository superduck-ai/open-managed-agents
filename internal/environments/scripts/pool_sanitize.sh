set -eu
pid1_exe=""; pid1_exe_loaded=0
load_pid1_exe() {
  if [ "$pid1_exe_loaded" = "0" ]; then
    pid1_exe=$(readlink -f /proc/1/exe 2>/dev/null || true)
    pid1_exe_loaded=1
  fi
}
list_non_self_pids() {
  keep_pids=" 1 "; cur=$$
  while [ -n "$cur" ] && [ "$cur" -gt 1 ]; do
    case "$keep_pids" in *" $cur "*) break ;; esac
    keep_pids="$keep_pids$cur "
    IFS= read -r stat_line < "/proc/$cur/stat" 2>/dev/null || break
    rest=${stat_line##*') '}; set -- $rest; cur=${2:-0}
  done
  non_self_pids=""
  for d in /proc/[0-9]*; do
    p=${d#/proc/}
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
    for p in $pids; do [ -d "/proc/$p" ] && alive="$alive $p"; done
    [ -n "$alive" ] || return 0; pids="$alive"
  done
  return 1
}
list_non_self_pids; cached_em_pids=""; cached_rclone_pids=""; cached_stray_pids=""
for pid in $non_self_pids; do
  [ -e "/proc/$pid" ] || continue
  exe=$(readlink -f "/proc/$pid/exe" 2>/dev/null || true)
  [ -n "$exe" ] || exe=$(tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null | awk '{print $1}' || true)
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
    [ -e "/proc/$pid" ] || continue
    exe=$(readlink -f "/proc/$pid/exe" 2>/dev/null || true)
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
[ -f __POOL_BASELINE_FILE__ ] || exit 17
( IFS= read -r expected < __POOL_BASELINE_FILE__; [ "$(__POOL_BASELINE_DIGEST__)" = "$expected" ] ) & baseline_pid=$!
clean_dir() { d="$1"; s1="${2:-}"; s2="${3:-}"; [ -d "$d" ] || return 0; for item in "$d"/* "$d"/.[!.]* "$d"/..?*; do [ -e "$item" ] || [ -L "$item" ] || continue; n=${item##*/}; [ "$n" = "$s1" ] || [ "$n" = "$s2" ] && continue; rm -rf -- "$item"; done; }
(
  py_ro=0
  if [ -d __POOL_READONLY_PYTHON__ ]; then while read -r _ mp _ opts _; do [ "$mp" = "__POOL_READONLY_PYTHON__" ] && case ",$opts," in *,ro,*) py_ro=1; break ;; esac; done < /proc/mounts; fi
  if [ "$py_ro" != "1" ]; then
    [ -d __POOL_READONLY_PYTHON__ ] && { find __POOL_READONLY_PYTHON__ -mindepth 4 -maxdepth 4 -print0 2>/dev/null | xargs -0 -r -P 4 rm -rf -- 2>/dev/null || true; }
    [ -d /home/user/.local ] && rm -rf /home/user/.local
  fi
  clean_dir /root .claude; clean_dir /root/.claude skills
  clean_dir /tmp rclone-mounts rclone-mount-config.json; clean_dir /home/user .local
  [ "$py_ro" = "1" ] && { clean_dir /home/user/.local share; clean_dir /home/user/.local/share oma; clean_dir /home/user/.local/share/oma python; }
  clean_dir /var/tmp; clean_dir /dev/shm; clean_dir /workspace
) & clean_bg_pid=$!
sync_writable_mounts() { while read -r _ mp fstype opts _; do case "$fstype" in fuse.rclone*) case ",$opts," in *,ro,*) ;; *) sync -f "$mp" ;; esac ;; esac; done < /proc/mounts; }
sync_writable_mounts
unmount_once() { target="$1"; umount "$target" 2>/dev/null || fusermount3 -u "$target" 2>/dev/null || fusermount -u "$target" 2>/dev/null; }
unmount_strict() {
  target="$1"; u=0
  while [ "$u" -lt 200 ]; do
    u=$((u+1)); unmount_once "$target" && return 0; ! mountpoint -q "$target" 2>/dev/null && return 0
    if [ "$u" -le 100 ]; then sleep 0.002; else sleep 0.01; fi
  done
  printf 'unmount_strict failed: %s\n' "$target" >&2; return 1
}
has_rclone_mount() { while read -r _ _ fstype _; do case "$fstype" in fuse.rclone*) return 0 ;; esac; done < /proc/mounts; return 1; }
set --; while read -r _ mp fstype _; do case "$fstype" in fuse.rclone*) set -- "$@" "$mp" ;; esac; done < /proc/mounts
if [ "$#" -gt 0 ] && ! umount "$@" 2>/dev/null; then
  unmount_pids=""
  while read -r _ mp fstype _; do case "$fstype" in fuse.rclone*) unmount_strict "$mp" & unmount_pids="$unmount_pids $!" ;; esac; done < /proc/mounts
  for upid in $unmount_pids; do wait "$upid" || exit 13; done
fi
if has_rclone_mount; then
  while read -r _ mp fstype _; do case "$fstype" in fuse.rclone*) unmount_strict "$mp" || exit 14 ;; esac; done < /proc/mounts
  has_rclone_mount && exit 16
fi
stop_pids_by_exe '/opt/rclone/rclone-filestore*' 0 1000 || exit 15
mountpoint -q /mnt/memory 2>/dev/null && { unmount_strict /mnt/memory || exit 18; }
rm -rf -- /tmp/rclone-mounts /tmp/rclone-mount-config.json /mnt/memory /mnt/session /mnt/user-data /mnt/transcripts /run/ccr
clean_dir /root/.claude/skills
wait "$clean_bg_pid"
[ -d /home/user ] && [ -d /tmp ] && [ -d /var/tmp ] && [ -d /dev/shm ] && [ -d /root/.claude/skills ] || mkdir -p /home/user /tmp /var/tmp /dev/shm /root/.claude/skills
wait "$baseline_pid" || exit 17

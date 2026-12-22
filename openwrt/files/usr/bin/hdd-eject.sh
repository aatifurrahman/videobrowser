#!/bin/sh
# Safe USB HDD status, unmount, spin-down, and remount helper for OpenWrt.
# Usage:
#   hdd-eject.sh status
#   hdd-eject.sh eject <disk>    (e.g. sda)
#   hdd-eject.sh remount

set -u

json_esc() {
	printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g; s/	/ /g'
}

# List "pid:comm" pairs holding open fd, cwd, root, or exe inside mountpoint $1
find_holders() {
	local mp="$1" self="$$" ppid="$PPID"
	local pdir pid link comm seen=" "
	for pdir in /proc/[0-9]*; do
		pid="${pdir##*/}"
		[ "$pid" = "$self" ] || [ "$pid" = "$ppid" ] && continue
		[ -r "$pdir/comm" ] || continue
		# Skip kernel threads (/proc/<pid>/exe symlink only exists for user processes)
		[ -L "$pdir/exe" ] || continue
		for link in "$pdir/cwd" "$pdir/root" "$pdir/exe" "$pdir"/fd/*; do
			[ -L "$link" ] || continue
			target="$(readlink "$link" 2>/dev/null)" || continue
			case "$target" in
				"$mp"|"$mp"/*)
					case "$seen" in
						*" $pid "*) ;;
						*)
							seen="${seen}${pid} "
							comm="$(cat "$pdir/comm" 2>/dev/null | tr -d '\n\r')"
							printf '%s:%s\n' "$pid" "$comm"
							break
							;;
					esac
					;;
			esac
		done
	done
}

# Check if any mountpoint in $1 is referenced by /etc/config/ksmbd
uses_ksmbd() {
	local mps="$1" mp p
	[ -f /etc/config/ksmbd ] || return 1
	for p in $(uci -q show ksmbd | sed -n "s/.*\.path='\(.*\)'/\1/p"); do
		for mp in $mps; do
			case "$p" in
				"$mp"|"$mp"/*) return 0 ;;
			esac
		done
	done
	return 1
}

disk_size_bytes() {
	local disk="$1" sec
	sec="$(cat "/sys/block/${disk}/size" 2>/dev/null)"
	case "$sec" in
		''|*[!0-9]*) echo 0 ;;
		*) awk -v s="$sec" 'BEGIN { printf "%.0f", s * 512 }' ;;
	esac
}

cmd_status() {
	local first_d=1 d vendor model size_b dev parts first_p part pdev mp fs opts avail_kb total_kb
	local holders hlist first_h entry pid comm mounted_any
	printf '{"disks":['
	for d in /sys/block/sd[a-z]; do
		[ -d "$d" ] || continue
		dev="${d##*/}"
		vendor="$(cat "$d/device/vendor" 2>/dev/null | sed 's/^ *//; s/ *$//')"
		model="$(cat "$d/device/model" 2>/dev/null | sed 's/^ *//; s/ *$//')"
		size_b="$(disk_size_bytes "$dev")"
		[ "$first_d" -eq 1 ] && first_d=0 || printf ','
		printf '{"name":"%s","dev":"/dev/%s","vendor":"%s","model":"%s","size_bytes":%s,"partitions":[' \
			"$(json_esc "$dev")" "$(json_esc "$dev")" "$(json_esc "$vendor")" "$(json_esc "$model")" "$size_b"

		first_p=1
		mounted_any=false
		for part in "$d"/"${dev}"[0-9]*; do
			[ -d "$part" ] || continue
			pdev="/dev/${part##*/}"
			mp=""
			fs=""
			opts=""
			total_kb=0
			avail_kb=0
			# Look up in /proc/mounts
			mline="$(awk -v dev="$pdev" '$1 == dev { print $2 "\t" $3 "\t" $4; exit }' /proc/mounts 2>/dev/null)"
			if [ -n "$mline" ]; then
				mp="$(printf '%s' "$mline" | cut -f1 | sed 's/\\040/ /g')"
				fs="$(printf '%s' "$mline" | cut -f2)"
				opts="$(printf '%s' "$mline" | cut -f3)"
				mounted_any=true
				dfline="$(df -k "$mp" 2>/dev/null | tail -n 1)"
				total_kb="$(printf '%s' "$dfline" | awk '{print $2+0}')"
				avail_kb="$(printf '%s' "$dfline" | awk '{print $4+0}')"
			fi
			[ "$first_p" -eq 1 ] && first_p=0 || printf ','
			printf '{"dev":"%s","mount":"%s","fs":"%s","total_kb":%s,"avail_kb":%s,"holders":[' \
				"$(json_esc "$pdev")" "$(json_esc "$mp")" "$(json_esc "$fs")" "${total_kb:-0}" "${avail_kb:-0}"
			if [ -n "$mp" ]; then
				first_h=1
				find_holders "$mp" | while IFS=: read -r pid comm; do
					[ "$first_h" -eq 1 ] && first_h=0 || printf ','
					printf '{"pid":%s,"comm":"%s"}' "$pid" "$(json_esc "$comm")"
				done
			fi
			printf ']}'
		done
		printf '],"mounted":%s}' "$mounted_any"
	done
	printf ']}\n'
}

cmd_eject() {
	local disk="${1:-}"
	case "$disk" in
		sd[a-z]) ;;
		/dev/sd[a-z]) disk="${disk#/dev/}" ;;
		*) printf '{"ok":false,"error":"invalid disk name"}\n'; return 1 ;;
	esac
	if [ ! -d "/sys/block/${disk}" ]; then
		printf '{"ok":false,"error":"disk /dev/%s not found"}\n' "$disk"
		return 1
	fi

	logger -t hdd-eject "Safe eject requested for /dev/${disk}"
	local mps mp steps="" failed=""

	# Collect mounted partitions for this disk (reverse sorted for clean unmount order)
	mps="$(awk -v prefix="/dev/${disk}" 'index($1, prefix) == 1 { mp=$2; gsub(/\\040/, " ", mp); print mp }' /proc/mounts 2>/dev/null | sort -r)"

	# 1) Stop videobrowser gracefully so it flushes index.json before unmount
	if /etc/init.d/videobrowser status >/dev/null 2>&1; then
		/etc/init.d/videobrowser stop >/dev/null 2>&1 || true
		steps="${steps}stopped videobrowser; "
	fi

	# 2) Stop ksmbd if any share resides on this disk
	if [ -n "$mps" ] && uses_ksmbd "$mps"; then
		if [ -x /etc/init.d/ksmbd ]; then
			/etc/init.d/ksmbd stop >/dev/null 2>&1 || true
			steps="${steps}stopped ksmbd; "
		fi
	fi

	# Give services a moment to flush and exit cleanly
	local i=0
	while [ "$i" -lt 8 ]; do
		if [ -s /var/run/videobrowser.pid ] && kill -0 "$(cat /var/run/videobrowser.pid 2>/dev/null)" 2>/dev/null; then
			sleep 1
			i=$((i + 1))
		else
			break
		fi
	done

	# 3) Terminate any remaining processes holding open handles on these mounts
	local pids=""
	for mp in $mps; do
		for entry in $(find_holders "$mp"); do
			pid="${entry%%:*}"
			pids="${pids} ${pid}"
		done
	done
	if [ -n "$pids" ]; then
		for pid in $pids; do kill -TERM "$pid" 2>/dev/null || true; done
		sleep 2
		for pid in $pids; do
			if kill -0 "$pid" 2>/dev/null; then
				kill -KILL "$pid" 2>/dev/null || true
			fi
		done
		steps="${steps}closed remaining holders; "
	fi

	# 4) Flush kernel buffers
	sync
	steps="${steps}synced buffers; "

	# 5) Unmount all partitions belonging to this disk
	for mp in $mps; do
		if ! umount "$mp" 2>/dev/null; then
			sleep 1
			if ! umount "$mp" 2>/dev/null; then
				failed="${failed}${mp} "
			fi
		fi
	done
	if [ -n "$failed" ]; then
		logger -t hdd-eject "Failed to unmount: ${failed}"
		printf '{"ok":false,"error":"Could not unmount: %s","steps":"%s"}\n' "$(json_esc "$failed")" "$(json_esc "$steps")"
		return 1
	fi
	[ -n "$mps" ] && steps="${steps}unmounted partitions; "

	# 6) Spin down drive immediately via hd-idle (expects bare disk name, e.g. "sda", NOT "/dev/sda")
	if command -v hd-idle >/dev/null 2>&1; then
		local hd_out
		hd_out="$(hd-idle -t "${disk}" 2>&1)"
		if [ $? -eq 0 ] && ! printf '%s' "$hd_out" | grep -qiE 'no such file|error|failed|denied|invalid'; then
			steps="${steps}spun down /dev/${disk}; "
		else
			logger -t hdd-eject "hd-idle failed for ${disk}: ${hd_out}"
			steps="${steps}spindown warning (${hd_out:-unknown}); "
		fi
	fi

	logger -t hdd-eject "Safe eject complete for /dev/${disk}: ${steps}"
	printf '{"ok":true,"disk":"/dev/%s","steps":"%s"}\n' "$disk" "$(json_esc "$steps")"
}

cmd_remount() {
	logger -t hdd-eject "Remounting USB storage and starting services"
	/sbin/block mount >/dev/null 2>&1 || true
	sleep 1
	if [ -x /etc/init.d/ksmbd ] && /etc/init.d/ksmbd enabled >/dev/null 2>&1; then
		/etc/init.d/ksmbd start >/dev/null 2>&1 || true
	fi
	if [ -x /etc/init.d/videobrowser ] && [ "$(uci -q get videobrowser.main.enabled)" = "1" ]; then
		/etc/init.d/videobrowser start >/dev/null 2>&1 || true
	fi
	printf '{"ok":true}\n'
}

case "${1:-status}" in
	status)  cmd_status ;;
	eject)   cmd_eject "${2:-}" ;;
	remount) cmd_remount ;;
	*)       printf '{"ok":false,"error":"usage: hdd-eject.sh status|eject <disk>|remount"}\n'; exit 1 ;;
esac

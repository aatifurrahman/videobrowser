'use strict';
'require view';
'require form';
'require rpc';
'require ui';
'require uci';
'require poll';

const callStatus = rpc.declare({ object: 'videobrowser', method: 'status', expect: {} });
const callDisks = rpc.declare({ object: 'videobrowser', method: 'disks', expect: { disks: [] } });
const callBrowse = rpc.declare({ object: 'videobrowser', method: 'browse', params: [ 'path' ], expect: {} });
const callAction = rpc.declare({ object: 'videobrowser', method: 'action', params: [ 'cmd' ], expect: {} });
const callEject = rpc.declare({ object: 'videobrowser', method: 'eject', params: [ 'disk' ], expect: {} });
const callRemount = rpc.declare({ object: 'videobrowser', method: 'remount', expect: {} });
const callInstall = rpc.declare({ object: 'videobrowser', method: 'install', params: [ 'version' ], expect: {} });

function fmtRSS(kb) { return (!kb || kb <= 0) ? '—' : (kb / 1024).toFixed(1) + ' MB'; }
function fmtSizeBytes(b) {
	if (!b || b <= 0) return '—';
	return b >= 1073741824 ? (b / 1073741824).toFixed(1) + ' GB' : (b / 1048576).toFixed(0) + ' MB';
}
function fmtSizeKB(kb) {
	if (!kb || kb <= 0) return '—';
	return kb >= 1048576 ? (kb / 1048576).toFixed(1) + ' GB' : (kb / 1024).toFixed(0) + ' MB';
}

function openDirPicker(title, startPath, onPick) {
	let current = startPath || '';
	const body = E('div', {});
	const pathLine = E('div', { style: 'margin-bottom:10px;display:flex;gap:8px;align-items:center;flex-wrap:wrap' });
	const listBox = E('div', { style: 'max-height:300px;overflow:auto;border:1px solid #ddd;border-radius:6px;padding:4px' });

	function load(p) {
		callBrowse(p || '').then(res => {
			current = res.path || '';
			while (pathLine.firstChild) pathLine.removeChild(pathLine.firstChild);
			if (current) {
				pathLine.appendChild(E('button', { class: 'btn cbi-button', click: () => load(res.parent || '') }, _('↑ Up')));
				pathLine.appendChild(E('code', {}, current));
			} else {
				pathLine.appendChild(E('span', {}, _('Select a mounted USB drive under /mnt/')));
			}

			while (listBox.firstChild) listBox.removeChild(listBox.firstChild);
			if (res.error) {
				listBox.appendChild(E('p', { style: 'padding:8px;color:#cf222e' }, res.error));
				return;
			}
			const dirs = res.dirs || [];
			if (!dirs.length) {
				listBox.appendChild(E('p', { style: 'padding:8px;opacity:.7' }, _('No subdirectories here.')));
				return;
			}
			dirs.forEach(d => {
				listBox.appendChild(E('div', {
					style: 'padding:7px 8px;cursor:pointer;border-bottom:1px solid #eee',
					click: () => load(d.path)
				}, [ E('strong', {}, '📁 '), d.name ]));
			});
		});
	}

	body.appendChild(pathLine);
	body.appendChild(listBox);
	load(startPath || '');

	ui.showModal(title, [
		body,
		E('div', { class: 'right', style: 'margin-top:12px' }, [
			E('button', { class: 'btn', click: ui.hideModal }, _('Cancel')),
			' ',
			E('button', {
				class: 'btn cbi-button-apply',
				click: () => {
					if (!current) { ui.addNotification(null, E('p', {}, _('Navigate into a mounted folder first.')), 'warning'); return; }
					ui.hideModal();
					onPick(current);
				}
			}, _('Select this folder'))
		])
	]);
}

function renderStatus(el, st, refreshAll) {
	if (!el || !st) return;
	const badge = st.running
		? E('span', { style: 'color:#1a7f37;font-weight:600' }, _('Running (PID ') + st.pid + ', RSS ' + fmtRSS(st.rss_kb) + ')')
		: E('span', { style: 'color:#cf222e;font-weight:600' }, _('Stopped'));
	const mnt = st.mounted
		? E('span', { style: 'color:#1a7f37' }, _('Mounted'))
		: E('span', { style: 'color:#bf8700' }, _('Not mounted'));
	const bin = st.bin_present
		? E('span', { style: 'color:#1a7f37' }, _('Installed') + (st.bin_version ? ' (' + st.bin_version + ')' : ''))
		: E('span', { style: 'color:#cf222e;font-weight:600' }, _('Missing: ') + st.binary);

	while (el.firstChild) el.removeChild(el.firstChild);
	el.appendChild(E('div', { class: 'cbi-value' }, [
		E('label', { class: 'cbi-value-title' }, _('Status')),
		E('div', { class: 'cbi-value-field' }, [ badge ])
	]));
	el.appendChild(E('div', { class: 'cbi-value' }, [
		E('label', { class: 'cbi-value-title' }, _('Media Root')),
		E('div', { class: 'cbi-value-field' }, [ mnt, ' — ', E('code', {}, st.root || '/mnt/media') ])
	]));
	el.appendChild(E('div', { class: 'cbi-value' }, [
		E('label', { class: 'cbi-value-title' }, _('Binary')),
		E('div', { class: 'cbi-value-field' }, [ bin ])
	]));
	el.appendChild(E('div', { class: 'cbi-value' }, [
		E('label', { class: 'cbi-value-title' }, _('Index / Thumbs')),
		E('div', { class: 'cbi-value-field' }, [
			(st.idx_present ? _('index.json present') : _('no index yet')) + ' · ' + (st.thumbs || 0) + ' ' + _('cached thumbnails')
		])
	]));

	const installBtn = E('button', {
		class: 'btn cbi-button cbi-button-action',
		style: 'margin-right:6px',
		click: () => {
			installBtn.disabled = true;
			installBtn.textContent = _('Downloading & verifying…');
			callInstall('latest').then(res => {
				if (res && res.ok) {
					ui.addNotification(null, E('p', {}, [ _('Installed '), E('code', {}, res.asset + ' ' + res.version), _(' (SHA-256 verified).') ]), 'info');
				} else {
					ui.addNotification(null, E('p', {}, _('Install failed: ') + ((res && res.error) || _('unknown error'))), 'danger');
				}
				refreshAll();
			}).catch(err => {
				ui.addNotification(null, E('p', {}, _('Install error: ') + err.message), 'danger');
				installBtn.disabled = false;
				installBtn.textContent = st.bin_present ? _('Update from GitHub') : _('Install from GitHub');
			});
		}
	}, st.bin_present ? _('Update from GitHub') : _('Install from GitHub'));

	const actions = [
		E('a', { class: 'btn cbi-button cbi-button-apply', href: st.url, target: '_blank', rel: 'noopener noreferrer', style: 'margin-right:8px' }, _('Open ') + st.url),
		installBtn,
		E('button', { class: 'btn cbi-button', style: 'margin-right:6px', click: () => callAction('start').then(refreshAll) }, _('Start')),
		E('button', { class: 'btn cbi-button cbi-button-reset', style: 'margin-right:6px', click: () => callAction('restart').then(refreshAll) }, _('Restart')),
		E('button', { class: 'btn cbi-button cbi-button-negative', click: () => callAction('stop').then(refreshAll) }, _('Stop'))
	];
	el.appendChild(E('div', { class: 'cbi-value' }, [
		E('label', { class: 'cbi-value-title' }, _('Actions')),
		E('div', { class: 'cbi-value-field' }, actions)
	]));

	// Fresh-start / missing binary helper card
	if (!st.bin_present) {
		const repo = st.release_repo || 'aatifurrahman/videobrowser';
		const manualCmd = 'curl -fsSL https://github.com/' + repo + '/releases/latest/download/videobrowser-linux-arm64 -o "' + st.binary + '" && chmod +x "' + st.binary + '"';
		el.appendChild(E('div', { class: 'alert-message warning', style: 'margin-top:8px' }, [
			E('p', {}, [ E('strong', {}, _('First-time setup: ')), _('Select your Media Root & Data Dir below (save & apply), ensure the USB drive is mounted, then click '), E('strong', {}, _('Install from GitHub')), _(' — or copy the binary manually:') ]),
			E('code', { style: 'display:block;margin-top:6px;word-break:break-all' }, manualCmd)
		]));
	}
}

function renderDisks(el, disks, refreshAll) {
	if (!el) return;
	while (el.firstChild) el.removeChild(el.firstChild);
	const list = Array.isArray(disks) ? disks : [];
	if (!list.length) {
		el.appendChild(E('div', { class: 'cbi-value' }, [
			E('div', { class: 'cbi-value-field' }, _('No USB/SCSI storage drives detected.'))
		]));
		return;
	}

	list.forEach(d => {
		const title = [ d.vendor, d.model ].filter(Boolean).join(' ') || _('USB Drive');
		const rows = (d.partitions || []).map(p => {
			const holders = (p.holders || []).map(h => h.comm + ' (' + h.pid + ')').join(', ');
			return E('tr', { class: 'tr' }, [
				E('td', { class: 'td' }, E('code', {}, p.dev)),
				E('td', { class: 'td' }, p.mount ? E('code', {}, p.mount) : E('em', {}, _('unmounted'))),
				E('td', { class: 'td' }, p.fs || '—'),
				E('td', { class: 'td' }, p.mount ? (fmtSizeKB(p.avail_kb) + ' / ' + fmtSizeKB(p.total_kb)) : '—'),
				E('td', { class: 'td' }, holders || _('none'))
			]);
		});

		const ejectBtn = E('button', {
			class: 'btn cbi-button cbi-button-negative',
			style: 'margin-right:8px',
			click: () => {
				if (!confirm(_('Safely eject and spin down ') + d.dev + ' (' + title + ')?\n\n' +
					_('This stops Video Browser & ksmbd, closes any processes using this drive, syncs buffers, unmounts all partitions, and spins down the HDD.'))) return;
				ejectBtn.disabled = true;
				ejectBtn.textContent = _('Ejecting…');
				callEject(d.name).then(res => {
					if (res && res.ok) {
						ui.addNotification(null, E('p', {}, [ _('Safe to unplug '), E('code', {}, d.dev), ' (' + (res.steps || 'done') + ')' ]), 'info');
					} else {
						ui.addNotification(null, E('p', {}, _('Eject failed: ') + ((res && res.error) || _('unknown error'))), 'danger');
					}
					refreshAll();
				}).catch(err => {
					ui.addNotification(null, E('p', {}, _('Eject error: ') + err.message), 'danger');
					refreshAll();
				});
			}
		}, _('Safe Eject & Spin Down'));

		const remountBtn = E('button', {
			class: 'btn cbi-button cbi-button-apply',
			click: () => {
				remountBtn.disabled = true;
				remountBtn.textContent = _('Remounting…');
				callRemount().then(() => {
					ui.addNotification(null, E('p', {}, _('Remounted storage and started enabled services.')), 'info');
					refreshAll();
				}).catch(err => {
					ui.addNotification(null, E('p', {}, _('Remount error: ') + err.message), 'danger');
					refreshAll();
				});
			}
		}, _('Remount & Start Services'));

		el.appendChild(E('div', { style: 'margin-bottom:14px' }, [
			E('div', { style: 'display:flex;justify-content:space-between;align-items:center;flex-wrap:wrap;gap:8px;margin-bottom:8px' }, [
				E('div', {}, [
					E('strong', {}, title), ' — ', E('code', {}, d.dev), ' (', fmtSizeBytes(d.size_bytes), ') ',
					d.mounted
						? E('span', { style: 'color:#1a7f37;font-weight:600;margin-left:6px' }, _('Mounted'))
						: E('span', { style: 'color:#bf8700;font-weight:600;margin-left:6px' }, _('Unmounted / Safe to unplug'))
				]),
				E('div', {}, d.mounted ? [ ejectBtn, remountBtn ] : [ remountBtn ])
			]),
			E('table', { class: 'table cbi-section-table' }, [
				E('tr', { class: 'tr table-titles' }, [
					E('th', { class: 'th' }, _('Partition')),
					E('th', { class: 'th' }, _('Mountpoint')),
					E('th', { class: 'th' }, _('FS')),
					E('th', { class: 'th' }, _('Free / Total')),
					E('th', { class: 'th' }, _('Active Processes'))
				]),
				...rows
			])
		]));
	});
}

return view.extend({
	load() {
		return Promise.all([
			callStatus().catch(() => ({})),
			callDisks().catch(() => ([]))
		]);
	},

	render([ initialStatus, initialDisks ]) {
		const m = new form.Map('videobrowser', _('Video Browser'),
			_('Lightweight HDD media review server with deduplication, bookmarks, safe eject, and GitHub Release binary installer.'));

		const statusEl = E('div', { class: 'cbi-section-node', id: 'vb-status' });
		const diskEl = E('div', { class: 'cbi-section-node', id: 'vb-disks' });
		const refreshAll = () => Promise.all([
			callStatus().then(s => renderStatus(statusEl, s, refreshAll)).catch(() => {}),
			callDisks().then(ds => renderDisks(diskEl, ds, refreshAll)).catch(() => {})
		]);

		const statusSec = m.section(form.NamedSection, 'main', 'videobrowser', _('Service Status & Installer'));
		statusSec.render = function() {
			renderStatus(statusEl, initialStatus, refreshAll);
			return E('fieldset', { class: 'cbi-section' }, [
				E('legend', {}, _('Service Status & Installer')),
				statusEl
			]);
		};

		const diskSec = m.section(form.NamedSection, 'main', 'videobrowser', _('USB Storage & Safe Eject'));
		diskSec.render = function() {
			renderDisks(diskEl, initialDisks, refreshAll);
			poll.add(refreshAll, 8);
			return E('fieldset', { class: 'cbi-section' }, [
				E('legend', {}, _('USB Storage & Safe Eject')),
				diskEl
			]);
		};

		const s = m.section(form.NamedSection, 'main', 'videobrowser', _('Configuration'));
		s.anonymous = true;

		let o = s.option(form.Flag, 'enabled', _('Enable service'));
		o.rmempty = false;

		o = s.option(form.Value, 'bind', _('Bind address'));
		o.datatype = 'ipaddr';
		o.default = '0.0.0.0';
		o.rmempty = false;

		o = s.option(form.Value, 'port', _('Port'));
		o.datatype = 'port';
		o.default = '4004';
		o.rmempty = false;

		o = s.option(form.Value, 'pin', _('PIN lock'), _('Leave empty to disable PIN authentication.'));
		o.password = true;
		o.rmempty = true;

		const pickRoot = s.option(form.Button, '_pick_root', _('Pick Media Root'));
		pickRoot.inputtitle = _('Browse HDD…');
		pickRoot.onclick = () => openDirPicker(_('Select Media Root'), uci.get('videobrowser', 'main', 'root') || '', p => {
			uci.set('videobrowser', 'main', 'root', p);
			const inp = document.querySelector('input[id$=".root"]');
			if (inp) inp.value = p;
		});

		o = s.option(form.Value, 'root', _('Media root (HDD)'));
		o.default = '/mnt/media';
		o.rmempty = false;

		const pickData = s.option(form.Button, '_pick_data', _('Pick Data Dir'));
		pickData.inputtitle = _('Browse HDD…');
		pickData.onclick = () => openDirPicker(_('Select Data Directory Base'), '', p => {
			const dd = p.replace(/\/+$/, '') + '/.videobrowser';
			const bin = dd + '/videobrowser';
			uci.set('videobrowser', 'main', 'data_dir', dd);
			uci.set('videobrowser', 'main', 'binary', bin);
			const di = document.querySelector('input[id$=".data_dir"]');
			const bi = document.querySelector('input[id$=".binary"]');
			if (di) di.value = dd;
			if (bi) bi.value = bin;
		});

		o = s.option(form.Value, 'data_dir', _('Index & thumbs directory'));
		o.default = '/mnt/media/.videobrowser';
		o.rmempty = false;

		o = s.option(form.Value, 'binary', _('Binary path (on HDD)'));
		o.default = '/mnt/media/.videobrowser/videobrowser';
		o.rmempty = false;

		o = s.option(form.Value, 'release_repo', _('GitHub release repo'));
		o.default = 'aatifurrahman/videobrowser';
		o.rmempty = false;

		o = s.option(form.Value, 'keep_name', _('Kept folder name'));
		o.default = 'kept';
		o.rmempty = false;

		o = s.option(form.Value, 'removable_name', _('Removable folder name'));
		o.default = 'removable';
		o.rmempty = false;

		o = s.option(form.ListValue, 'keep_mode', _('Keep mode'));
		o.value('move', _('Move (instant rename on same HDD)'));
		o.value('copy', _('Copy'));
		o.default = 'move';

		o = s.option(form.Flag, 'preserve_dirs', _('Preserve subdirectories'), _('When unchecked (default), moved files go flat into kept/ and removable/.'));
		o.default = '0';

		o = s.option(form.Flag, 'full_hash', _('Full SHA-256 verification'));
		o.default = '1';

		o = s.option(form.Value, 'mem_limit', _('Go memory limit (GOMEMLIMIT)'));
		o.default = '64MiB';
		o.rmempty = false;

		return m.render();
	}
});

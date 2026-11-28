// exocomp landing page
(function () {
  'use strict';

  /* Theme ------------------------------------------------------------------ */

  var darkQuery = window.matchMedia('(prefers-color-scheme: dark)');
  var consoleImg = document.getElementById('console-shot');
  var themeBtns = Array.prototype.slice.call(document.querySelectorAll('[data-theme-set]'));

  function resolveTheme(pref) {
    if (pref === 'system') {
      return darkQuery.matches ? 'dark' : 'light';
    }
    return pref === 'light' ? 'light' : 'dark';
  }

  function applyTheme(pref, persist) {
    var normalized = (pref === 'dark' || pref === 'light' || pref === 'system') ? pref : 'dark';
    var resolved = resolveTheme(normalized);
    document.documentElement.dataset.theme = resolved;
    document.documentElement.dataset.themePref = normalized;
    if (persist) {
      try { localStorage.setItem('exocomp-theme', normalized); } catch (e) {}
    }

    themeBtns.forEach(function (btn) {
      btn.setAttribute('aria-pressed', btn.dataset.themeSet === normalized ? 'true' : 'false');
    });

    if (consoleImg) {
      var nextSrc = resolved === 'dark' ? consoleImg.dataset.dark : consoleImg.dataset.light;
      if (nextSrc && consoleImg.getAttribute('src') !== nextSrc) {
        consoleImg.setAttribute('src', nextSrc);
      }
    }
  }

  themeBtns.forEach(function (btn) {
    btn.addEventListener('click', function () {
      applyTheme(btn.dataset.themeSet, true);
    });
  });

  darkQuery.addEventListener('change', function () {
    if (document.documentElement.dataset.themePref === 'system') {
      applyTheme('system', false);
    }
  });

  applyTheme(document.documentElement.dataset.themePref || 'dark', false);

  /* Mobile navigation ------------------------------------------------------ */

  var header = document.querySelector('.site-header');
  var navToggle = document.getElementById('nav-toggle');
  var nav = document.getElementById('site-nav');

  function setNav(open, returnFocus) {
    if (!header || !navToggle) return;
    header.classList.toggle('nav-open', open);
    navToggle.setAttribute('aria-expanded', open ? 'true' : 'false');
    navToggle.setAttribute('aria-label', open ? 'Close navigation' : 'Open navigation');
    if (open && nav) {
      var first = nav.querySelector('a');
      if (first) first.focus();
    } else if (returnFocus) {
      navToggle.focus();
    }
  }

  if (navToggle && header) {
    navToggle.addEventListener('click', function () {
      var open = !header.classList.contains('nav-open');
      setNav(open, !open);
    });
    if (nav) {
      nav.addEventListener('click', function (e) {
        if (e.target.closest('a')) setNav(false, false);
      });
    }
    document.addEventListener('keydown', function (e) {
      if (e.key !== 'Escape' || !header.classList.contains('nav-open')) return;
      setNav(false, true);
    });
    document.addEventListener('click', function (e) {
      if (!header.classList.contains('nav-open')) return;
      if (e.target.closest('.site-header')) return;
      setNav(false, false);
    });
    window.addEventListener('resize', function () {
      if (window.innerWidth > 820) setNav(false, false);
    });
  }

  /* Shared roving-tabindex tab helper -------------------------------------- */

  function wireTabs(tablist, activate) {
    if (!tablist) return null;
    var tabs = Array.prototype.slice.call(tablist.querySelectorAll('[role="tab"]'));
    if (!tabs.length) return null;

    function select(tab, focus) {
      tabs.forEach(function (t) {
        var on = t === tab;
        t.classList.toggle('is-active', on);
        t.setAttribute('aria-selected', on ? 'true' : 'false');
        t.tabIndex = on ? 0 : -1;
      });
      var panelId = tab.getAttribute('aria-controls');
      if (panelId && tab.id) {
        var panel = document.getElementById(panelId);
        if (panel && panel.getAttribute('role') === 'tabpanel') {
          panel.setAttribute('aria-labelledby', tab.id);
        }
      }
      if (focus) tab.focus();
      activate(tab);
    }

    tabs.forEach(function (tab, i) {
      tab.addEventListener('click', function () { select(tab, false); });
      tab.addEventListener('keydown', function (e) {
        var next = null;
        if (e.key === 'ArrowRight') next = tabs[(i + 1) % tabs.length];
        else if (e.key === 'ArrowLeft') next = tabs[(i - 1 + tabs.length) % tabs.length];
        else if (e.key === 'Home') next = tabs[0];
        else if (e.key === 'End') next = tabs[tabs.length - 1];
        if (next) {
          e.preventDefault();
          select(next, true);
        }
      });
    });

    return { select: select, tabs: tabs };
  }

  /* Hero terminal switcher ------------------------------------------------- */

  var termSolo = document.getElementById('term-solo');
  var termTeam = document.getElementById('term-team');
  var termCtrl = wireTabs(document.querySelector('.term-tabs'), function (tab) {
    var name = tab.dataset.termTab;
    if (termSolo) termSolo.hidden = name !== 'solo';
    if (termTeam) termTeam.hidden = name !== 'team';
  });

  function setTermTab(name) {
    if (!termCtrl) return;
    var match = termCtrl.tabs.filter(function (t) { return t.dataset.termTab === name; })[0];
    if (match) termCtrl.select(match, false);
  }

  /* Band 2: Follow a Run scenario topology --------------------------------- */

  var SCENARIOS = [
    {
      inIdx: 0,
      outIdxs: [0, 3],
      chipText: 'PLAN SAVED',
      chipClass: 'chip-accent',
      hubDesc: 'Acquires workspace lock in SQLite, runs tofu plan against stored HTTP state, and leaves infrastructure untouched.',
      hubRule: 'Rule: scheduled plans save diffs and wait; apply never auto-runs on drift.',
      arrives: 'Daily 04:00 timer fires inside exocompd with no external cron daemon.',
      checked: 'Locks workspace k3s in SQLite and syncs repository at pinned commit.',
      gated: 'Drift detected (+0 ~1 -0). Saves plan #19 and moves to ASKING.',
      executed: 'Pushes summary diff to ntfy with signed Approve and Reject actions.',
      cmd: '$ exocomp jobs get 19  # actor=timer  workspace=k3s  exit=0',
      state: 'ASKING',
      stateChip: 'chip-wait',
      artifact: 'plan-19.tfplan · lock released'
    },
    {
      inIdx: 1,
      outIdxs: [0, 3],
      chipText: '4-EYES CHECK',
      chipClass: 'chip-accent',
      hubDesc: 'Verifies caller token identity against the plan creator before promoting an apply job onto the execution lock.',
      hubRule: 'Rule: bob queued job #42, so bob gets HTTP 403 on approve; alice approves.',
      arrives: 'bob queues plan #42 via CLI or browser using his named bearer token.',
      checked: 'Diff reviewed in Console; alice submits approval with her separate token.',
      gated: 'Service layer confirms approver != submitter and stamps approved_by=alice.',
      executed: 'Applies plan #42 against SQLite HTTP state and records exit code 0.',
      cmd: '$ exocomp jobs get 42  # created_by=bob  approved_by=alice  exit=0',
      state: 'SUCCEEDED',
      stateChip: 'chip-ok',
      artifact: 'state serial 9 · audit stamped'
    },
    {
      inIdx: 2,
      outIdxs: [1],
      chipText: 'ENV + 0600 FILE',
      chipClass: 'chip-accent',
      hubDesc: 'Unseals SOPS age keys into job env and Ansible Vault passwords into 0600 per-job private files, scrubbing log lines.',
      hubRule: 'Rule: secret bytes stay out of Git and job logs; private files unlink on exit.',
      arrives: 'Signed Git push webhook queues site.yml against production inventory.',
      checked: 'Host group locks prevent overlapping plays on db-01 and edge-02.',
      gated: 'Preflight diff finishes cleanly; exocompd streams Ansible task output live.',
      executed: 'Exit code 0 marks run SUCCEEDED; private job files unlink automatically.',
      cmd: '$ exocomp jobs get 48  # playbook=site.yml  sops+vault=scoped  exit=0',
      state: 'SUCCEEDED',
      stateChip: 'chip-ok',
      artifact: 'commit 8c41b2a · 14 hosts green'
    },
    {
      inIdx: 0,
      outIdxs: [2, 3],
      chipText: 'DR GUARD',
      chipClass: 'chip-ok',
      hubDesc: 'Snapshots SQLite DB, encrypted secrets bundle, and bare Git mirrors into standard restic repositories.',
      hubRule: 'Rule: recovery uses only age + restic CLI tools, never exocomp code.',
      arrives: 'Offsite backup timer triggers and checks Litestream WAL lag first.',
      checked: 'Validates destination restic repo lock and pings external dead-man URL.',
      gated: 'Runs unattended (non-destructive snapshot) within 1.5 GB cgroup memory limit.',
      executed: 'Stores snapshot #a3f9c2 and resets 48h dead-man alert countdown.',
      cmd: '$ exocomp backup list  # nas01=16h ago  restic=age-encrypted  exit=0',
      state: 'ARMED',
      stateChip: 'chip-ok',
      artifact: 'snapshot #a3f9c2 · WAL synced'
    },
    {
      inIdx: 3,
      outIdxs: [0, 3],
      chipText: 'AGENT GATE',
      chipClass: 'chip-wait',
      hubDesc: 'Grants coding agents readonly or operator scope via POST /mcp while separating approval into the approve scope.',
      hubRule: 'Rule: MCP operator tokens cannot approve gated runs; approval needs human review.',
      arrives: 'Coding agent calls workspace_plan on workspace staging over POST /mcp.',
      checked: 'Daemon binds token actor codex-op, locks staging, runs dry-run plan.',
      gated: 'Enters ASKING immediately; agent attempt to approve without approve scope fails 403.',
      executed: 'Human reviews diff in Web UI or TUI, approves apply, or rejects in one click.',
      cmd: '$ exocomp jobs get 53  # actor=agent:codex  scope=operator  waiting=human',
      state: 'ASKING',
      stateChip: 'chip-wait',
      artifact: 'plan-53.tfplan · human gate'
    }
  ];

  function alignWires() {
    var board = document.getElementById('route-board');
    var svg = document.getElementById('route-svg');
    var hub = document.getElementById('route-hub');
    if (!board || !svg || !hub) return;
    var br = board.getBoundingClientRect();
    if (br.width < 100 || br.height < 100) return;

    svg.setAttribute('viewBox', '0 0 ' + Math.round(br.width) + ' ' + Math.round(br.height));
    var hr = hub.getBoundingClientRect();
    var hubLeftX = hr.left - br.left;
    var hubRightX = hr.right - br.left;
    var hubMidY = hr.top - br.top + hr.height / 2;

    for (var i = 0; i < 4; i++) {
      var inNode = document.getElementById('in-' + i);
      var wireIn = document.getElementById('wire-in-' + i);
      if (inNode && wireIn) {
        var ir = inNode.getBoundingClientRect();
        var x1 = ir.right - br.left;
        var y1 = ir.top - br.top + ir.height / 2;
        var dx = (hubLeftX - x1) * 0.5;
        wireIn.setAttribute('d',
          'M ' + x1.toFixed(1) + ' ' + y1.toFixed(1) +
          ' C ' + (x1 + dx).toFixed(1) + ' ' + y1.toFixed(1) + ', ' +
          (hubLeftX - dx).toFixed(1) + ' ' + hubMidY.toFixed(1) + ', ' +
          hubLeftX.toFixed(1) + ' ' + hubMidY.toFixed(1)
        );
      }

      var outNode = document.getElementById('out-' + i);
      var wireOut = document.getElementById('wire-out-' + i);
      if (outNode && wireOut) {
        var or = outNode.getBoundingClientRect();
        var x2 = or.left - br.left;
        var y2 = or.top - br.top + or.height / 2;
        var dx2 = (x2 - hubRightX) * 0.5;
        wireOut.setAttribute('d',
          'M ' + hubRightX.toFixed(1) + ' ' + hubMidY.toFixed(1) +
          ' C ' + (hubRightX + dx2).toFixed(1) + ' ' + hubMidY.toFixed(1) + ', ' +
          (x2 - dx2).toFixed(1) + ' ' + y2.toFixed(1) + ', ' +
          x2.toFixed(1) + ' ' + y2.toFixed(1)
        );
      }
    }
  }

  function renderScenario(idx) {
    var s = SCENARIOS[idx] || SCENARIOS[0];
    for (var i = 0; i < 4; i++) {
      var inEl = document.getElementById('in-' + i);
      var wireIn = document.getElementById('wire-in-' + i);
      var outEl = document.getElementById('out-' + i);
      var wireOut = document.getElementById('wire-out-' + i);
      var outLit = s.outIdxs.indexOf(i) !== -1;
      if (inEl) inEl.classList.toggle('is-lit', i === s.inIdx);
      if (wireIn) wireIn.classList.toggle('is-lit', i === s.inIdx);
      if (outEl) outEl.classList.toggle('is-lit', outLit);
      if (wireOut) wireOut.classList.toggle('is-lit', outLit);
    }

    var hubChip = document.getElementById('hub-chip');
    if (hubChip) {
      hubChip.className = 'chip ' + s.chipClass;
      hubChip.innerHTML = '<span class="chip-dot"></span><span>' + s.chipText + '</span>';
    }
    var hubDesc = document.getElementById('hub-desc');
    var hubRule = document.getElementById('hub-rule');
    if (hubDesc) hubDesc.textContent = s.hubDesc;
    if (hubRule) hubRule.textContent = s.hubRule;

    var stepArrives = document.getElementById('step-arrives');
    var stepChecked = document.getElementById('step-checked');
    var stepGated = document.getElementById('step-gated');
    var stepExecuted = document.getElementById('step-executed');
    if (stepArrives) stepArrives.textContent = s.arrives;
    if (stepChecked) stepChecked.textContent = s.checked;
    if (stepGated) stepGated.textContent = s.gated;
    if (stepExecuted) stepExecuted.textContent = s.executed;

    var receiptCmd = document.getElementById('receipt-cmd');
    var receiptChip = document.getElementById('receipt-chip');
    var receiptState = document.getElementById('receipt-state');
    var receiptArtifact = document.getElementById('receipt-artifact');
    if (receiptCmd) receiptCmd.textContent = s.cmd;
    if (receiptChip) receiptChip.className = 'chip ' + s.stateChip;
    if (receiptState) receiptState.textContent = s.state;
    if (receiptArtifact) receiptArtifact.textContent = s.artifact;

    alignWires();
  }

  var routeCtrl = wireTabs(document.querySelector('.route-pills'), function (tab) {
    renderScenario(Number(tab.dataset.job));
  });

  function setScenario(idx) {
    if (!routeCtrl) return;
    var match = routeCtrl.tabs[idx] || routeCtrl.tabs[0];
    if (match) routeCtrl.select(match, false);
  }

  /* Band 3: Plate 1 toggle (crop-plan-diff vs crop-job-log) ---------------- */

  var plateImg = document.getElementById('plate1-img');
  var plateTitle = document.getElementById('plate1-title');
  var plateDesc = document.getElementById('plate1-desc');

  wireTabs(document.querySelector('.plate-switch'), function (tab) {
    if (!plateImg || !plateTitle || !plateDesc) return;
    if (tab.dataset.plate === 'log') {
      plateImg.src = 'assets/screenshots/crop-job-log.webp';
      plateImg.width = 1316;
      plateImg.height = 888;
      plateImg.alt = 'Live OpenTofu apply stdout and stderr stream for job 20';
      plateTitle.textContent = 'Live apply log and exit status';
      plateDesc.textContent = 'Every stdout and stderr line streams over SSE with registered secret values scrubbed before storage.';
    } else {
      plateImg.src = 'assets/screenshots/crop-plan-diff.webp';
      plateImg.width = 1510;
      plateImg.height = 805;
      plateImg.alt = 'Saved OpenTofu plan diff highlighting kubernetes_config_map.marker drift before approval';
      plateTitle.textContent = 'Saved plan diff and four-eyes gate';
      plateDesc.textContent = 'Inspect resource attribute changes before an apply runs. Submitting an apply plan locks out the submitter from approving it.';
    }
  });

  /* Band 7: Install tab switcher ------------------------------------------- */

  var installContainer = document.getElementById('install-container');
  var installBinary = document.getElementById('install-binary');
  var installLabel = document.getElementById('install-label');
  var installCopy = document.querySelector('[data-copy-target="install-snippet"]');

  wireTabs(document.querySelector('.install .tabbar'), function (tab) {
    var name = tab.dataset.installTab;
    if (installContainer) installContainer.hidden = name !== 'container';
    if (installBinary) installBinary.hidden = name !== 'binary';
    if (installLabel) {
      installLabel.textContent = name === 'container'
        ? 'Rootless container with local SQLite volume'
        : 'Static Linux binary and five-minute verification';
    }
    if (installCopy) installCopy.textContent = 'Copy';
  });

  /* Copy buttons ----------------------------------------------------------- */

  document.querySelectorAll('[data-copy-target]').forEach(function (btn) {
    btn.addEventListener('click', function () {
      var target = btn.dataset.copyTarget;
      var text = '';
      if (target === 'hero-term') {
        var pane = (termSolo && !termSolo.hidden) ? termSolo : termTeam;
        if (pane) text = pane.innerText;
      } else if (target === 'install-snippet') {
        var pre = (installContainer && !installContainer.hidden) ? installContainer : installBinary;
        if (pre) text = pre.innerText;
      }
      if (!text) return;
      var resetLabel = function (label) {
        btn.textContent = label;
        window.setTimeout(function () { btn.textContent = 'Copy'; }, 1600);
      };
      if (navigator.clipboard && navigator.clipboard.writeText) {
        navigator.clipboard.writeText(text).then(
          function () { resetLabel('Copied'); },
          function () { resetLabel('Copy failed'); }
        );
      } else {
        resetLabel('Copy failed');
      }
    });
  });

  /* URL state init for sharing & wire alignment ---------------------------- */

  var urlParams = new URLSearchParams(window.location.search);
  var qTab = urlParams.get('tab');
  if (qTab === 'team' || qTab === 'solo') setTermTab(qTab);
  var qJob = urlParams.get('job');
  setScenario(qJob !== null ? Math.max(0, Math.min(4, Number(qJob) || 0)) : 0);

  window.addEventListener('load', alignWires);
  window.addEventListener('resize', alignWires);
  if (window.requestAnimationFrame) {
    window.requestAnimationFrame(alignWires);
  }
})();

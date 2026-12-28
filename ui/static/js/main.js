// HTMX event handlers for stackr.

// Log HTMX errors to the console.
document.addEventListener('htmx:responseError', function(evt) {
    console.error('HTMX request failed:', evt.detail.xhr.status, evt.detail.xhr.statusText);
});

// Re-initialize components after HTMX swaps.
document.addEventListener('htmx:afterSwap', function(evt) {
    // Bring what the answer said into view: the first field showing an
    // error, else the note a Section drew by its form. Nearest: no jump when
    // it is already on screen. An SSE outerHTML swap has no target.
    // An outerHTML swap leaves target as the old, detached node: read the
    // new one by its id. A refused field folded in a closed <details> (Show
    // advanced) opens it, so the reason can be seen.
    var t = evt.detail.target;
    if (t && !t.isConnected) t = t.id ? document.getElementById(t.id) : null;
    if (!t || !t.querySelector) return;
    t.querySelectorAll('.field-error[data-has-error="true"]').forEach(function (e) {
        for (var d = e.closest('details'); d; d = d.parentElement.closest('details')) d.open = true;
    });
    var hit = t.querySelector('.field-error[data-has-error="true"]') || t.querySelector('[data-acted]');
    if (hit) {
        hit.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    }
});

// Handle HTMX send errors (network failures).
document.addEventListener('htmx:sendError', function(evt) {
    console.error('HTMX network error for:', evt.detail.elt);
});

// A live tab ([data-live]: it polls itself or follows a job stream) that
// loses the panel, as during an upgrade's restart, says Reconnecting and holds
// its buttons. The poll keeps going and the stream reconnects with backoff;
// the next good poll swaps the whole tab back in, a reopened stream lifts it.
(function () {
    function mark(evt, lost) {
        var live = evt.target.closest && evt.target.closest('[data-live]');
        if (!live) return;
        live.querySelectorAll('[data-reconnecting]').forEach(function (n) { n.hidden = !lost; });
        live.querySelectorAll('button').forEach(function (b) { b.disabled = lost; });
    }
    ['htmx:sendError', 'htmx:responseError', 'htmx:sseError'].forEach(function (name) {
        document.addEventListener(name, function (evt) { mark(evt, true); });
    });
    document.addEventListener('htmx:sseOpen', function (evt) { mark(evt, false); });
})();

// Live refreshes of a drawer (data-poll-guard on the polling element) wait
// while the viewer is busy: a confirm dialog is open, and, by token, a field
// of the drawer has focus ("fields"), a row under the element's parent is
// expanded ("rows"), focus is inside the parent ("region"), or a [data-hold]
// element sits under it ("hold": an open edit, a pending change, a revealed
// secret). htmx filters
// would need 'unsafe-eval', so the check lives here. Token "dirty" waits
// while any field under the parent differs from the value it arrived with
// (half-typed, however focus left); "dirty-drawer" says the same of the whole
// drawer. Token "outside" lets a dialog that is not inside the element's own
// parent stay open (a list that refreshes behind its add dialog). data-poll-retry names an event to fire again in 3s, for a refresh no
// timer repeats; one retry is pending per element.
function pollDirty(root) {
    if (!root) return false;
    return Array.prototype.some.call(root.querySelectorAll('input,select,textarea'), function (f) {
        if (f.type === 'hidden' || f.type === 'submit' || f.type === 'button' || f.type === 'file') return false;
        if (f.dataset && 'look' in f.dataset) return false; // a canvas view option, kept in the browser
        if (f.type === 'checkbox' || f.type === 'radio') return f.checked !== f.defaultChecked;
        if (f.tagName === 'SELECT') {
            if (!f.multiple) {
                // no option marked selected: the browser picks option 0, so that is the default
                var d = Array.prototype.findIndex.call(f.options, function (o) { return o.defaultSelected; });
                return f.selectedIndex !== (d < 0 ? 0 : d);
            }
            return Array.prototype.some.call(f.options, function (o) { return o.selected !== o.defaultSelected; });
        }
        return f.value !== f.defaultValue;
    });
}
window.pollDirty = pollDirty;
function openDialog(g, box) {
    if (g.indexOf('outside') < 0) return document.querySelector('dialog[open]');
    return Array.prototype.some.call(document.querySelectorAll('dialog[open]'), function (d) { return box && box.contains(d); });
}
function focusedField(drawer, g) {
    var f = drawer.querySelector('input:focus,textarea:focus,select:focus');
    return f && !(g.indexOf('outside') >= 0 && f.closest('dialog'));
}
function pollBusy(el) {
    var g = el.getAttribute('data-poll-guard');
    var drawer = el.closest('#drawer-view'), box = el.parentElement;
    return openDialog(g, box) ||
        (g.indexOf('fields') >= 0 && drawer && focusedField(drawer, g)) ||
        (g.indexOf('rows') >= 0 && box && box.querySelector('details[open]')) ||
        (g.indexOf('region') >= 0 && box && box.matches(':focus-within')) ||
        (g.indexOf('hold') >= 0 && box && box.querySelector('[data-hold]')) ||
        (/(^| )dirty( |$)/.test(g) && pollDirty(box)) ||
        (g.indexOf('dirty-drawer') >= 0 && pollDirty(drawer));
}
document.addEventListener('htmx:beforeRequest', function (evt) {
    var el = evt.detail.elt, g = el.getAttribute && el.getAttribute('data-poll-guard');
    if (g === null) return;
    var busy = pollBusy(el);
    if (!busy) {
        // beforeSwap only sees the swap target: mark the request with its poller
        if (evt.detail.xhr) evt.detail.xhr._poller = el;
        return;
    }
    evt.preventDefault();
    pollRetry(el);
});
function pollRetry(el) {
    var again = el.getAttribute('data-poll-retry');
    if (again && !el._pollRetry) {
        el._pollRetry = setTimeout(function () {
            el._pollRetry = null;
            if (el.isConnected) htmx.trigger(el, again);
        }, 3000);
    }
}
// A poll already in flight when the viewer got busy (dialog opened, field
// focused or edited) must not swap on return: the redraw would close the
// dialog or wipe the edit. The whole guard is re-evaluated here.
document.addEventListener('htmx:beforeSwap', function (evt) {
    // detail.elt is the swap target (htmx 2.0.4); the poller rode on the xhr
    var el = evt.detail.xhr && evt.detail.xhr._poller;
    if (!el || !pollBusy(el)) return;
    evt.detail.shouldSwap = false;
    pollRetry(el);
});

// A live region that can hold an open form (data-sse-guard, on the element
// with sse-swap) drops a stream update while the viewer is busy there: a
// dialog is open, a form or plan is held open (details[data-form][open],
// [data-hold]), a field has focus or differs from what arrived. A plain
// details never holds: the morph swap keeps it open. The region fetches
// itself (data-sse-refetch, a page holding it) as soon as the viewer is free.
// Closing a form (Cancel) resets it, so what was typed no longer counts and a
// re-opened form shows what is stored.
document.addEventListener('toggle', function (evt) {
    var d = evt.target;
    if (!d || !d.matches || !d.matches('details[data-form]') || d.open) return;
    Array.prototype.forEach.call(d.querySelectorAll('form'), function (f) {
        f.reset();
        // reset fires no change: let fields that follow another (show-when) catch up
        Array.prototype.forEach.call(f.querySelectorAll('input,select,textarea'), function (i) {
            i.dispatchEvent(new Event('change', { bubbles: true }));
        });
    });
}, true);
function sseBusy(el) {
    return document.querySelector('dialog[open]') ||
        el.querySelector('details[data-form][open],[data-hold],input:focus,select:focus,textarea:focus') ||
        pollDirty(el);
}
document.addEventListener('htmx:sseBeforeMessage', function (evt) {
    var el = evt.target;
    if (!el || !el.hasAttribute || !el.hasAttribute('data-sse-guard') || !sseBusy(el)) return;
    evt.preventDefault();
    sseRefetch(el);
});
function sseRefetch(el) {
    if (el._sseWait) return;
    function go() {
        if (el.isConnected && sseBusy(el)) return;
        clearInterval(el._sseWait);
        el._sseWait = null;
        if (el.isConnected) htmx.ajax('GET', el.getAttribute('data-sse-refetch'), { target: el, select: '#' + el.id + ' > *', swap: 'morph:innerHTML' });
    }
    el._sseWait = setInterval(go, 1000);
    go();
}
// A stream that opens again (a blip, a panel restart) asks with what the page
// first drew, so the server cannot tell that a later update is now stale: the
// region fetches itself.
document.addEventListener('htmx:sseOpen', function (evt) {
    var el = evt.target;
    if (!el || !el.hasAttribute || !el.hasAttribute('data-sse-guard')) return;
    if (el._sseOpened) sseRefetch(el);
    el._sseOpened = true;
});

// A stream that dropped and opened again (a proxy reload, a lost network)
// may have missed changes, and a state that went and came back sends nothing
// on its own. So the first open after a drop fires the stream's refresh once,
// through the poll guard: the event named by data-poll-retry on the element or
// under it. Only a drop arms it, so a morph, a close or a replaced element
// starts no cycle. A stream with sse-close (a job) resumes by Last-Event-ID
// and is left alone; a canvas (#graph) fetches its page through graph-stale.
document.addEventListener('htmx:sseError', function (evt) { evt.target._sseDropped = true; });
document.addEventListener('htmx:sseOpen', function (evt) {
    var el = evt.target;
    if (!el._sseDropped) return;
    el._sseDropped = false;
    if (el.hasAttribute('sse-close')) return;
    if (el.id === 'graph') { document.dispatchEvent(new Event('graph-stale')); return; }
    var r = el.hasAttribute('data-poll-retry') ? el : el.querySelector('[data-poll-retry]');
    if (!r) return;
    var log = el.querySelector('log-pane [sse-connect]');
    r._log = log && log.getAttribute('sse-connect');
    htmx.trigger(r, r.getAttribute('data-poll-retry'));
});
// That refresh starts an open log anew with its last lines: the pane says so, unless it is another container's log.
document.addEventListener('htmx:afterSwap', function (evt) {
    var c = evt.detail && evt.detail.requestConfig, r = c && c.elt;
    if (!r || !r._log) return;
    var p = document.querySelector('side-drawer log-pane'), s = p && p.querySelector('[sse-connect]');
    if (s && s.getAttribute('sse-connect') === r._log) p.setAttribute('gap', '');
    r._log = null;
});

// Live regions that hold one stream each ([data-stream]: the header's problem
// banner, Overview's tab) are connected only while the tab is visible, so a
// background tab costs no reads. With STACKR_LIVE=sse it also saves
// connections: a browser allows 6 per host over HTTP/1.1. Hidden: the stream is closed and sse-connect taken
// off. Visible again: the attribute is back and htmx processes the element
// anew, so the sse extension opens a fresh stream, which sends the current
// state at connect. The extension's own reconnect after an error is left alone
// while the tab is visible (a stream still connecting or open is never doubled).
(function () {
    // Each element that has a stream. htmx does not close a stream
    // whose element was dropped without its cleanup (a morph, a clone, a drawer
    // emptied by replaceChildren), so the sweep closes those once they are off the page.
    var opened = new Set();
    // when the element is processed, not at sseOpen: one dropped while still connecting must go too
    document.addEventListener('htmx:afterProcessNode', function (evt) {
        if (evt.target.hasAttribute && evt.target.hasAttribute('sse-connect')) opened.add(evt.target);
    });
    function sweep() {
        opened.forEach(function (el) {
            if (el.isConnected) return;
            opened.delete(el);
            var d = el['htmx-internal-data'];
            if (d && d.sseEventSource) d.sseEventSource.close();
        });
    }
    document.addEventListener('htmx:afterSettle', sweep);
    document.addEventListener('drawer-closed', sweep);
    setInterval(sweep, 15000); // a bare remove() fires no event; the beat is off in sse mode
    function live(el) {
        var d = el['htmx-internal-data'], s = d && d.sseEventSource;
        return !!s && s.readyState !== 2; // open, or the extension is reconnecting it
    }
    function connect(el) {
        if (live(el)) return;
        el.setAttribute('sse-connect', el.getAttribute('data-stream'));
        var d = el['htmx-internal-data'];
        if (d) d.initHash = null; // same attributes as before: make htmx process it again
        htmx.process(el);
    }
    function disconnect(el) {
        var d = el['htmx-internal-data'];
        if (d && d.sseEventSource) d.sseEventSource.close();
        el.removeAttribute('sse-connect'); // a reconnect timer then finds nothing to open
    }
    function sync(root) {
        var els = root.querySelectorAll ? Array.prototype.slice.call(root.querySelectorAll('[data-stream]')) : [];
        if (root.matches && root.matches('[data-stream]')) els.push(root);
        els.forEach(document.hidden ? disconnect : connect);
    }
    document.addEventListener('htmx:load', function (evt) { sync(evt.target); });
    document.addEventListener('visibilitychange', function () { sync(document); });
})();

// A change-triggered request (a field's blur) that would swap away the button
// being pressed is dropped when the target says data-press-wins: the redraw
// lands between mousedown and mouseup and the click is lost. The button's own
// request carries the typed fields instead.
var pressedBtn = null;
document.addEventListener('pointerdown', function (evt) {
    pressedBtn = evt.target && evt.target.closest ? evt.target.closest('button') : null;
}, true);
['pointerup', 'pointercancel'].forEach(function (n) {
    document.addEventListener(n, function () { setTimeout(function () { pressedBtn = null; }, 0); }, true);
});
document.addEventListener('htmx:beforeRequest', function (evt) {
    var d = evt.detail, t = d.target, ev = d.requestConfig && d.requestConfig.triggeringEvent;
    if (pressedBtn && ev && ev.type === 'change' && t && t.hasAttribute('data-press-wins') && t.contains(pressedBtn)) evt.preventDefault();
});

// Re-validate a field while typing, but only once it is already showing an
// error. Pairs with hx-trigger="blur, hamr:revalidate" on the input. The
// condition lives here rather than in an hx-trigger [...] filter because htmx
// compiles those with Function(), which needs 'unsafe-eval' in the CSP.
// Fields are matched to their error span by the id convention in
// components/form: <input name="x"> <-> <span id="error-x" data-has-error>.
// data-hamr-watch="y" watches another field's error span instead (cross-field).
document.addEventListener('input', function(evt) {
    var el = evt.target;
    if (!el.name) return;
    var err = document.getElementById('error-' + (el.dataset.hamrWatch || el.name));
    if (!err || err.dataset.hasError !== 'true') return;
    clearTimeout(el._hamrRevalidate);
    el._hamrRevalidate = setTimeout(function() { htmx.trigger(el, 'hamr:revalidate'); }, 300);
});

// The add-variable form's Secret toggle: a secret's value is a password input
// (not only CSS-masked), so it is not readable by the page's text tools.
document.addEventListener('change', function (evt) {
    var el = evt.target;
    if (!el.matches || !el.matches('input[type=checkbox][name=add_kind]')) return;
    var form = el.closest('form');
    if (!form) return;
    form.querySelectorAll('input[name^="add_value."]').forEach(function (v) {
        v.type = el.checked ? 'password' : 'text';
    });
});

// A link with data-focus (the form's error summary) moves focus to the field it names.
document.addEventListener('click', function (evt) {
    var a = evt.target.closest('[data-focus]');
    if (!a) return;
    var el = document.getElementById(a.dataset.focus) || document.querySelector('[name="' + a.dataset.focus + '"]');
    if (!el) return;
    evt.preventDefault();
    el.focus();
});

// Copy-to-clipboard buttons: any element with data-copy copies its value and
// flashes "Copied" for a moment.
document.addEventListener('click', function (evt) {
    var btn = evt.target.closest('[data-copy]');
    if (!btn || !navigator.clipboard) return; // plain http has no clipboard
    navigator.clipboard.writeText(btn.dataset.copy).then(function () {
        // the original text is kept once: a second click inside the window must not capture "Copied"
        if (btn.dataset.copyWas === undefined) btn.dataset.copyWas = btn.textContent;
        btn.textContent = 'Copied';
        clearTimeout(btn._copyTimer);
        btn._copyTimer = setTimeout(function () {
            btn.textContent = btn.dataset.copyWas;
            delete btn.dataset.copyWas;
        }, 1500);
    });
});

// Repo picker: the repository / branch / file-path trio on the config-as-code
// form. The repository list is already in the page (the install gate loaded
// it), so filtering is local and instant; branch and path have to be asked for,
// because neither is knowable until a repository is picked.
(function () {
    function pickerOf(el) { return el.closest && el.closest('[data-repo-picker]'); }

    // options() re-reads the DOM every time rather than caching: the form is
    // re-rendered by htmx on every save, and a cached list would go stale.
    function options(p) { return Array.prototype.slice.call(p.querySelectorAll('.combo-option')); }

    function close(p) {
        var list = p.querySelector('[data-combo-list]');
        list.hidden = true;
        p.querySelector('[data-combo-input]').setAttribute('aria-expanded', 'false');
        options(p).forEach(function (o) { o.setAttribute('aria-selected', 'false'); });
    }

    // filter shows what matches and marks where, so a long list reads as an
    // answer rather than as a wall to scroll.
    function connectorOf(p) {
        var sel = p.closest('form').querySelector('[name="connector_id"]');
        return sel ? sel.value : '';
    }

    // noRepos shows the "No repositories found" note while the chosen
    // connector has none to offer (the server drew it for the first one).
    function noRepos(p) {
        var note = p.closest('form').querySelector('[data-no-repos]');
        if (!note) return;
        var cid = connectorOf(p);
        note.hidden = options(p).some(function (o) { return !cid || !o.dataset.connector || o.dataset.connector === cid; });
    }

    function filter(p) {
        var cid = connectorOf(p);
        var input = p.querySelector('[data-combo-input]');
        var q = input.value.trim().toLowerCase();
        var shown = 0;
        options(p).forEach(function (o) {
            var v = o.dataset.value, i = q ? v.toLowerCase().indexOf(q) : -1;
            // repos tagged with a connector are offered only to that one
            var hit = (!q || i >= 0) && (!cid || !o.dataset.connector || o.dataset.connector === cid);
            o.hidden = !hit;
            o.setAttribute('aria-selected', 'false');
            if (hit && i >= 0) {
                o.textContent = '';
                o.appendChild(document.createTextNode(v.slice(0, i)));
                var m = document.createElement('mark');
                m.textContent = v.slice(i, i + q.length);
                o.appendChild(m);
                o.appendChild(document.createTextNode(v.slice(i + q.length)));
            } else if (hit) {
                o.textContent = v;
            }
            if (hit) shown++;
        });
        var list = p.querySelector('[data-combo-list]');
        list.hidden = shown === 0;
        input.setAttribute('aria-expanded', String(shown > 0));
    }

    function active(p) { return p.querySelector('.combo-option[aria-selected="true"]'); }

    function move(p, dir) {
        var vis = options(p).filter(function (o) { return !o.hidden; });
        if (!vis.length) return;
        var i = vis.indexOf(active(p));
        vis.forEach(function (o) { o.setAttribute('aria-selected', 'false'); });
        i = i < 0 ? (dir > 0 ? 0 : vis.length - 1) : (i + dir + vis.length) % vis.length;
        vis[i].setAttribute('aria-selected', 'true');
        vis[i].scrollIntoView({ block: 'nearest' });
    }

    // No data-picker-base, nothing to ask: the branch and path lookups
    // stay quiet and the fields take what is typed.
    function base(p) {
        var sel = p.closest('form').querySelector('[name="connector_id"]');
        var id = sel ? sel.value : '';
        return id && p.dataset.pickerBase ? p.dataset.pickerBase + '/' + encodeURIComponent(id) : '';
    }

    function ask(p, path, params, then) {
        var b = base(p);
        if (!b) return;
        fetch(b + path + '?' + new URLSearchParams(params), { headers: { Accept: 'application/json' } })
            .then(function (r) { return r.ok ? r.json() : null; })
            .then(function (d) { if (d) then(d); })
            .catch(function () { /* the field still accepts anything typed */ });
    }

    // checkFile says whether the path is already in the repo. Both answers are
    // useful: "not there" means the plan will be an empty org, which is worth
    // knowing before it runs rather than after.
    // Debounced: every call is a GitHub API request, and typing a path is a
    // dozen keystrokes.
    var fileTimer;
    function checkFile(p) {
        clearTimeout(fileTimer);
        fileTimer = setTimeout(function () { checkFileNow(p); }, 300);
    }
    // The repo's YAML files at the branch fill the path's datalist, so the
    // browser filters them as the path is typed. One fetch per repo and
    // branch; typing the path only re-reads the cached list.
    function checkFileNow(p) {
        var pathIn = p.querySelector('[data-path-input]');
        var note = p.querySelector('[data-path-note]');
        var repo = p.querySelector('[data-combo-input]').value.trim();
        if (!note || !repo.includes('/')) return;
        var ref = p.querySelector('[data-branch-input]').value.trim();
        var key = repo + '@' + ref;
        function show(files) {
            var path = pathIn.value.trim() || pathIn.placeholder;
            var found = files.indexOf(path) >= 0;
            note.textContent = found ? path + ' found in this branch.' : path + ' is not in this branch yet.';
            note.classList.toggle('text-rw-warning', !found);
            note.classList.toggle('text-rw-faint', found);
        }
        if (p._filesKey === key) { show(p._files); return; }
        note.textContent = '';
        ask(p, '/files', { repo: repo, ref: ref }, function (files) {
            p._filesKey = key;
            p._files = files;
            var dl = p.querySelector('[data-path-list]');
            if (dl) {
                dl.innerHTML = '';
                files.forEach(function (f) {
                    var o = document.createElement('option');
                    o.value = f;
                    dl.appendChild(o);
                });
            }
            show(files);
        });
    }

    function pick(p, opt) {
        var input = p.querySelector('[data-combo-input]');
        input.value = opt.dataset.value;
        close(p);
        var branch = p.querySelector('[data-branch-input]');
        if (branch && !branch.value.trim() && opt.dataset.branch) branch.value = opt.dataset.branch;
        ask(p, '/branches', { repo: opt.dataset.value }, function (names) {
            var dl = p.querySelector('[data-branch-list]');
            if (!dl) return;
            dl.innerHTML = '';
            names.forEach(function (n) {
                var o = document.createElement('option');
                o.value = n;
                dl.appendChild(o);
            });
        });
        checkFile(p);
    }

    document.addEventListener('input', function (e) {
        var p = pickerOf(e.target);
        if (!p) return;
        if (e.target.matches('[data-combo-input]')) filter(p);
        if (e.target.matches('[data-branch-input], [data-path-input]')) checkFile(p);
    });
    // another connector reads other repos: the list, branches and file lookups follow it
    document.addEventListener('change', function (e) {
        if (!e.target.matches || !e.target.matches('[name="connector_id"]')) return;
        var p = e.target.closest('form').querySelector('[data-repo-picker]');
        if (p) { close(p); checkFile(p); noRepos(p); }
    });
    document.addEventListener('focusin', function (e) {
        var p = pickerOf(e.target);
        if (p && e.target.matches('[data-combo-input]')) filter(p);
        // A saved repo was never picked on this page: list its files now.
        if (p && e.target.matches('[data-path-input]')) checkFileNow(p);
    });
    document.addEventListener('keydown', function (e) {
        var p = pickerOf(e.target);
        if (!p || !e.target.matches('[data-combo-input]')) return;
        if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
            e.preventDefault();
            move(p, e.key === 'ArrowDown' ? 1 : -1);
        } else if (e.key === 'Enter') {
            var a = active(p);
            // Enter with nothing highlighted is a plain submit: the field
            // accepts a repo that is not in the list.
            if (a) { e.preventDefault(); pick(p, a); }
        } else if (e.key === 'Escape') {
            close(p);
        }
    });
    // mousedown, not click: the input blurs first otherwise and the list is
    // already gone by the time the click lands.
    document.addEventListener('mousedown', function (e) {
        var p = pickerOf(e.target);
        if (!p) {
            document.querySelectorAll('[data-repo-picker]').forEach(close);
            return;
        }
        var opt = e.target.closest('.combo-option');
        if (opt) { e.preventDefault(); pick(p, opt); }
    });
})();

// The sharing control (components.Share): the org boxes count only under
// "Only these orgs", so they are disabled, and not posted, under the others.
document.addEventListener('change', function (evt) {
    var radio = evt.target;
    var share = radio.type === 'radio' && radio.closest('[data-share]');
    if (!share) return;
    share.querySelectorAll('[data-share-org]').forEach(function (b) { b.disabled = radio.value !== 'only'; });
});

// An input with data-follows="name" fills itself from that field of its
// form plus data-suffix as the name is typed (the add-node Address), until
// it is edited by hand (data-edited).
document.addEventListener('input', function (evt) {
    var t = evt.target;
    if (t.matches && t.matches('[data-follows]')) {
        t.setAttribute('data-edited', '');
        return;
    }
    if (!t.form || !t.name) return;
    t.form.querySelectorAll('[data-follows="' + t.name + '"]:not([data-edited])').forEach(function (f) {
        var suffix = f.getAttribute('data-suffix') || '';
        f.value = t.value.trim() && suffix ? t.value.trim() + suffix : '';
    });
});

// Forms that must not submit natively (htmx drives them, or a change event
// does): the script-free form of onsubmit="return false", which the CSP
// refuses.
document.addEventListener('submit', function (evt) {
    if (evt.target.hasAttribute && evt.target.hasAttribute('data-nosubmit')) evt.preventDefault();
});

// The add-domain form's live preview of the address being added.
document.addEventListener('input', function (evt) {
    var f = evt.target.closest && evt.target.closest('form[data-dom-preview]');
    if (!f) return;
    var h = (f.domain && f.domain.value) ? ((f.sub.value.trim() ? f.sub.value.trim() + '.' : '') + f.domain.value) : f.host.value.trim();
    var m = f.querySelector('[data-dom]');
    if (m && f.domain.value) m.textContent = f.domain.value;
    f.querySelector('[data-preview]').textContent = 'http' + (f.https.checked ? 's' : '') + '://' + h;
});

// The canvas View panel (#graph-view, a popover inside the canvas) stays open
// while its switches are used: a server switch reloads #main and the canvas
// stream redraws #graph, both replacing the panel closed. Remember it was
// open before the swap and reopen the new one after, so the graph behind it
// updates while the panel stays put.
(function () {
    var wasOpen = false;
    function open() {
        var p = document.getElementById('graph-view');
        return !!(p && p.matches && p.matches(':popover-open'));
    }
    document.addEventListener('htmx:beforeSwap', function () {
        wasOpen = wasOpen || open();
    });
    document.addEventListener('htmx:afterSettle', function () {
        if (!wasOpen) return;
        wasOpen = false;
        var p = document.getElementById('graph-view');
        if (p && p.showPopover && !open()) p.showPopover();
    });
})();

// The releases window (components/relwindow.templ): a <details> that stays
// open or closed as the viewer left it, in the address (?rel=1 or 0) and in
// localStorage when the address says nothing, and whose rows stay open while
// the "releases" event patches the list. The org chart's switch ("Org config"
// or "All", ?relview=) is kept the same way and, being an attribute of the
// window, survives the patches; a redrawn canvas gets both back on load.
(function () {
    var KEY = 'rel-window', VIEW = 'rel-view', held = [];
    function keep(name, key, value) {
        var url = new URL(location.href);
        url.searchParams.set(name, value);
        history.replaceState(history.state, '', url);
        try { localStorage.setItem(key, value); } catch (e) { /* private mode */ }
    }
    function saved(name, key) {
        var v = new URL(location.href).searchParams.get(name);
        if (v !== null) return v;
        try { return localStorage.getItem(key); } catch (e) { return null; }
    }
    document.addEventListener('toggle', function (evt) {
        if (evt.target.id !== 'rel-window') return;
        keep('rel', KEY, evt.target.open ? '1' : '0');
    }, true);
    document.addEventListener('click', function (evt) {
        var b = evt.target.closest && evt.target.closest('[data-view-set]');
        var w = b && b.closest('#rel-window');
        if (!w) return;
        evt.preventDefault(); // a button in the bar is not the bar
        w.dataset.view = b.dataset.viewSet;
        keep('relview', VIEW, b.dataset.viewSet);
    });
    document.addEventListener('htmx:load', function (evt) {
        var w = evt.target.id === 'rel-window' ? evt.target : evt.target.querySelector && evt.target.querySelector('#rel-window');
        if (!w) return;
        var open = saved('rel', KEY);
        if (open !== null) w.open = open === '1';
        if ('view' in w.dataset) w.dataset.view = saved('relview', VIEW) === 'org' ? 'org' : 'all';
    });
    // #rel-q is hx-preserve'd across the screen's swaps; Clear filters drops q, so empty the box with it.
    document.addEventListener('click', function (evt) {
        var q = evt.target.closest && evt.target.closest('[data-rel-clear]') && document.getElementById('rel-q');
        if (q) q.value = '';
    });
    document.addEventListener('htmx:sseBeforeMessage', function (evt) {
        if (evt.target.id !== 'rel-body') return;
        held = Array.prototype.map.call(evt.target.querySelectorAll('details[open][data-id]'), function (d) { return d.dataset.id; });
    });
    document.addEventListener('htmx:afterSwap', function (evt) {
        // an SSE swap sets no detail.target; the event's own target is the swapped node
        var b = evt.target && evt.target.closest && evt.target.closest('#rel-body');
        if (!b) return;
        held.forEach(function (id) {
            var d = b.querySelector('details[data-id="' + id + '"]');
            if (d) d.open = true;
        });
    });
})();

// A canvas dropped a stream update while a note had focus: fetch the page's graph now.
// Once the fetch has landed, the canvas stream opens again, so its footers and graph come after the fetched
// markup and an old answer cannot land on a newer frame. A failed fetch leaves the stream alone.
document.addEventListener('graph-stale', function () {
    // The stream swaps the canvas inside #graph (which owns the SSE connection): do the same, and leave ?drawer= out so no drawer is touched.
    var u = new URL(location.href);
    u.searchParams.delete('drawer');
    htmx.ajax('GET', u.pathname + u.search, { target: '#graph', select: '#graph > *', swap: 'innerHTML' }).then(function () {
        var g = document.getElementById('graph');
        if (!g) return;
        var d = g['htmx-internal-data'];
        if (d) d.initHash = null; // same sse-connect as before: htmx would skip the element
        htmx.process(g); // the sse extension closes the old stream and opens a new one
    }, function () {});
});

// Idiomorph keeps element instances, so custom elements that draw themselves in
// connectedCallback (local-time, waiting-select, confirm-dialog) would keep the
// server's raw markup. Re-create them, as the old outerHTML swap did, keeping focus.
function remount(root) {
    Array.prototype.forEach.call(root.querySelectorAll('*'), function (e) {
        if (e.localName.indexOf('-') < 0 || !e.isConnected) return;
        var a = document.activeElement, i = a && e.contains(a) ? Array.prototype.indexOf.call(e.querySelectorAll('*'), a) : -1;
        var c = e.cloneNode(true);
        e.replaceWith(c);
        htmx.process(c);
        if (i >= 0) c.querySelectorAll('*')[i].focus();
    });
}
// A <details data-keep-open> (a problem group) stays as the viewer left it
// when an event lands: its open attribute is not morphed.
function keepOpen(name, node, type) {
    if (name === 'open' && node.matches && node.matches('details[data-keep-open]')) return false;
    // main.js sets sse-connect on a [data-stream] element itself: the server's markup has none
    if (name === 'sse-connect' && type === 'remove' && node.hasAttribute && node.hasAttribute('data-stream')) return false;
}
// Keyboard focus on a problem button ([data-act], components/problems.templ)
// survives a morph. The button stays focused while it exists (idiomorph keeps
// the node). When its row goes, focus moves to the same button of the next
// row, else the previous one's, else the region itself; a row that stays but
// lost that button hands focus to its other button.
function problemFocusBefore(target) {
    var a = document.activeElement;
    if (!a || !a.matches || !a.matches('[data-act]') || !target.contains(a)) return null;
    var row = a.closest('[data-row]'), scope = a.closest('#problem-region, #tab-overview');
    if (!row || !scope) return null;
    var rows = Array.prototype.map.call(scope.querySelectorAll('[data-row]'), function (r) { return r.id; });
    var i = rows.indexOf(row.id);
    return { kind: a.dataset.act, scope: scope.id, row: row.id, after: rows.slice(i + 1), before: rows.slice(0, i).reverse() };
}
function problemFocusAfter(m) {
    var a = document.activeElement;
    if (a && a !== document.body && a.isConnected) return;
    function inRow(id, kind) {
        var r = document.getElementById(id);
        if (!r) return null;
        var bs = Array.prototype.filter.call(r.querySelectorAll('[data-act]'), function (b) { return b.closest('[data-row]') === r && b.offsetParent !== null; });
        return bs.filter(function (b) { return b.dataset.act === kind; })[0] || bs[0] || null;
    }
    var b = inRow(m.row, m.kind);
    for (var i = 0; !b && i < m.after.length; i++) b = inRow(m.after[i], m.kind);
    for (var j = 0; !b && j < m.before.length; j++) b = inRow(m.before[j], m.kind);
    (b || document.getElementById(m.scope)).focus();
}
// A busy button is aria-disabled, not disabled: it keeps focus and sends nothing.
document.addEventListener('htmx:beforeRequest', function (evt) {
    var b = evt.detail.elt;
    if (b.getAttribute && b.getAttribute('aria-disabled') === 'true' && b.hasAttribute('data-act')) evt.preventDefault();
});
// The out of date bar's Reload (live-socket.ts reveals it). A listener, not an inline handler: the CSP forbids those.
document.addEventListener('click', function (evt) {
    if (evt.target.closest && evt.target.closest('[data-reload]')) location.reload();
});
// Enter held down repeats: only the first press acts, never the row that moved up under the focus.
document.addEventListener('keydown', function (evt) {
    if (evt.repeat && (evt.key === 'Enter' || evt.key === ' ') && evt.target.closest && evt.target.closest('[data-act]')) {
        evt.preventDefault();
        evt.stopPropagation();
    }
}, true);
function morph(target, fragment, style) {
    var held = problemFocusBefore(target);
    // only a live region (data-sse-guard) keeps what the viewer opened; any other swap is the server's answer
    var guarded = !!(target.closest && target.closest('[data-sse-guard]'));
    var nodes = Idiomorph.morph(target, fragment.children, {
        morphStyle: style,
        callbacks: { beforeAttributeUpdated: function (a, n, mode) {
            if (keepOpen(a, n, mode) === false) return false;
            // a details the viewer opened stays open in a live region
            return !(guarded && a === 'open' && mode === 'remove' && n.tagName === 'DETAILS' && !n.hasAttribute('data-form'));
        } }
    });
    if (held) problemFocusAfter(held);
    Array.prototype.forEach.call(style === 'innerHTML' ? [target] : nodes, function (n) { if (n.querySelectorAll) remount(n); });
    return nodes;
}

htmx.defineExtension('morph', {
    isInlineSwap: function(swapStyle) {
        return swapStyle === 'morph' || swapStyle === 'morph:outerHTML';
    },
    handleSwap: function(swapStyle, target, fragment) {
        if (swapStyle === 'morph' || swapStyle === 'morph:outerHTML') return morph(target, fragment, 'outerHTML');
        if (swapStyle === 'morph:innerHTML') return morph(target, fragment, 'innerHTML');
    }
});

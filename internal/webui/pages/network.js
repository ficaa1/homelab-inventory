// The Network page: speed test, VPN, WAN, connection quality, traffic, routes
// and seeding, read from the network plugin's own API. Each source loads and
// fails on its own; a failed refresh keeps the last answer, dimmed, with its age.
(function () {
  "use strict";
  var ID = "network";
  var REFRESH = 60000;
  var VIEW_LOADS = {
    overview: ["summary", "metrics", "routes"],
    vpn: ["summary", "metrics", "redirects"],
    traffic: ["metrics", "traffic"],
    routes: ["routes"],
    seeding: ["summary", "torrents"],
    speedtest: []
  };
  var SPEED_VIEWS = { overview: true, speedtest: true };
  var PHASES = { latency: "Measuring ping", download: "Downloading", upload: "Uploading" };

  var open = {};   // details kept open across re-renders, by key
  var s = null;    // the shown page's state; null while hidden
  var rootEl = null;

  // ------------------------------------------------------------ formatting

  function num(v) { return typeof v === "number" && isFinite(v); }
  function bps(v) {
    if (!num(v)) return "—";
    var u = ["b/s", "kb/s", "Mb/s", "Gb/s"], i = 0;
    while (Math.abs(v) >= 1000 && i < u.length - 1) { v /= 1000; i++; }
    return (v < 10 && i > 0 ? v.toFixed(1) : Math.round(v)) + " " + u[i];
  }
  function size(v) { return !num(v) ? "—" : v === 0 ? "0 B" : HI.bytes(v); }
  function bytesPs(v) { return !num(v) ? "—" : v === 0 ? "0 B/s" : HI.bytes(v) + "/s"; }
  function ms(v) { return !num(v) ? "—" : (v < 1 ? v.toFixed(2) : v < 10 ? v.toFixed(1) : Math.round(v)) + " ms"; }
  function pct(v) { return !num(v) ? "—" : (v > 0 && v < 0.1 ? "<0.1" : v < 10 && v % 1 ? v.toFixed(1) : Math.round(v)) + "%"; }
  function mbps(v) { return !num(v) ? "—" : v < 10 ? v.toFixed(1) : String(Math.round(v)); }
  function age(secs) {
    if (!num(secs)) return "—";
    secs = Math.max(0, secs);
    return secs < 90 ? Math.round(secs) + "s" : secs < 5400 ? Math.round(secs / 60) + "m" : secs < 172800 ? Math.round(secs / 3600) + "h" : Math.round(secs / 86400) + "d";
  }
  function since(iso) { var t = iso ? new Date(iso).getTime() : NaN; return isFinite(t) ? (Date.now() - t) / 1000 : null; }
  function span(secs) {
    if (!num(secs)) return "—";
    secs = Math.max(0, Math.floor(secs));
    var d = Math.floor(secs / 86400), h = Math.floor(secs % 86400 / 3600), m = Math.floor(secs % 3600 / 60);
    return d ? d + "d " + h + "h" : h ? h + "h " + m + "m" : m + "m";
  }
  function clock(t) { return new Date(t * 1000).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }); }
  function state(status) {
    return status === "not configured" ? "Not configured" : status === "unavailable" ? "Unavailable" : status === "cutoff" ? "Cut off" : status ? status.charAt(0).toUpperCase() + status.slice(1) : "Unavailable";
  }

  // ------------------------------------------------------------ building blocks
  // Class names and element structure are the Network panel's (net-*, ops-*),
  // so network.css carries its rules unchanged.

  function h(tag, attrs, kids) { return HI.h(tag, attrs, kids); }
  function chip(text, tone, title, icon) {
    return h("span", { class: "net-chip" + (tone ? " " + tone : ""), title: title || null }, [icon ? HI.iconNode(icon, "sm") : null, text]);
  }
  function ageChip(secs) { return chip(age(secs), "", "Age", "clock"); }
  function muted(text) { return h("div", { class: "ops-muted", text: text }); }
  function skel(big) { return h("div", { class: "skel", role: "status", "aria-label": "Loading" }, [h("span", { class: "sk" + (big ? " n" : "") })]); }
  function card(cls, icon, label, chips, body) {
    return h("section", { class: "ops-card net-card" + (cls ? " " + cls : "") }, [
      h("h2", {}, [HI.iconNode(icon, "sm"), label, h("span", { class: "net-chips" }, chips || [])])].concat(body));
  }
  function details(key, cls, summary, detail) {
    return h("details", { class: cls, "data-hn": key, open: !!open[key] }, [h("summary", { "data-hn-focus": "details:" + key }, summary), h("div", { class: "ops-detail" }, detail)]);
  }
  function facts(rows) {
    var dl = h("dl", { class: "protection-facts" });
    rows.forEach(function (r) { dl.appendChild(h("dt", { text: r[0] })); dl.appendChild(h("dd", { text: r[1] })); });
    return dl;
  }
  function meter(v) {
    return h("div", { class: "ops-meter" }, [h("i", { style: "width:" + Math.max(0, Math.min(100, v)) + "%" })]);
  }
  function link(view, label) {
    return h("button", { class: "btn hn-link", type: "button", onclick: function (e) { e.preventDefault(); HI.go(HI.link(ID, view)); } }, [label]);
  }

  // Gaps (null) lift the pen: unknown is never drawn as zero.
  var NS = "http://www.w3.org/2000/svg";
  function svg(tag, attrs) {
    var el = document.createElementNS(NS, tag);
    Object.keys(attrs).forEach(function (k) { el.setAttribute(k, String(attrs[k])); });
    return el;
  }
  function path(points, w, hgt, lo, hi, t0, dt, pad) {
    var d = "", pen = false, last = null;
    points.forEach(function (p) {
      if (!num(p[1])) { pen = false; return; }
      var x = pad + (w - 2 * pad) * (p[0] - t0) / dt, y = hgt - pad - (hgt - 2 * pad) * (p[1] - lo) / (hi - lo);
      d += (pen ? "L" : "M") + x.toFixed(1) + " " + y.toFixed(1);
      pen = true; last = [x, y];
    });
    return { d: d, last: last };
  }
  function range(vals, zero) {
    var lo = Math.min.apply(null, vals), hi = Math.max.apply(null, vals);
    if (zero) lo = Math.min(0, lo);
    if (hi === lo) { if (zero && lo === 0) hi = 1; else { lo = hi - 1; hi = lo + 2; } }
    return [lo, hi];
  }
  function spark(points, opts) {
    opts = opts || {};
    var cls = "net-spark" + (opts.cls ? " " + opts.cls : "");
    var pts = (Array.isArray(points) ? points : []).filter(function (p) { return Array.isArray(p) && num(p[0]); });
    var vals = pts.filter(function (p) { return num(p[1]); }).map(function (p) { return p[1]; });
    if (vals.length < 2) return h("span", { class: cls, "aria-hidden": "true" });
    var w = opts.w || 64, hgt = opts.h || 20, r = range(vals, opts.zero);
    var t0 = pts[0][0], dt = Math.max(1, pts[pts.length - 1][0] - t0);
    var line = path(pts, w, hgt, r[0], r[1], t0, dt, 2);
    var el = svg("svg", { class: cls, viewBox: "0 0 " + w + " " + hgt, preserveAspectRatio: "none", "aria-hidden": "true" });
    el.appendChild(svg("path", { d: line.d, fill: "none", stroke: "currentColor", "stroke-width": 1.5, "stroke-linejoin": "round", "stroke-linecap": "round", "vector-effect": "non-scaling-stroke" }));
    if (opts.dot !== false && line.last) el.appendChild(svg("circle", { cx: line.last[0].toFixed(1), cy: line.last[1].toFixed(1), r: 2, fill: "currentColor" }));
    return el;
  }

  // A larger history chart for the Traffic view: shared scale, a dashed grid at
  // the halves, the peak and the window's ends as text outside the SVG.
  function chart(title, series, fmt) {
    var all = [], ts = [];
    series.forEach(function (x) { (x.points || []).forEach(function (p) { if (Array.isArray(p) && num(p[0])) { ts.push(p[0]); if (num(p[1])) all.push(p[1]); } }); });
    var legend = h("div", { class: "hn-legend" }, series.map(function (x) {
      var last = null;
      (x.points || []).forEach(function (p) { if (num(p[1])) last = p[1]; });
      return h("span", { class: "hn-key " + x.cls }, [h("i"), x.name, h("b", { text: fmt(last) })]);
    }));
    var head = h("div", { class: "hn-chart-head" }, [h("span", { class: "hn-chart-title", text: title }), legend]);
    if (all.length < 2) return h("div", { class: "hn-chart" }, [head, muted("No history yet")]);
    var w = 600, hgt = 120, r = range(all, true), t0 = Math.min.apply(null, ts), dt = Math.max(1, Math.max.apply(null, ts) - t0);
    var el = svg("svg", { class: "hn-plot", viewBox: "0 0 " + w + " " + hgt, preserveAspectRatio: "none", role: "img", "aria-label": title });
    [0.5, 1].forEach(function (f) {
      var y = (hgt - 2 - (hgt - 4) * f).toFixed(1);
      el.appendChild(svg("line", { x1: 0, x2: w, y1: y, y2: y, class: "hn-gl", "vector-effect": "non-scaling-stroke" }));
    });
    el.appendChild(svg("line", { x1: 0, x2: w, y1: hgt - 2, y2: hgt - 2, class: "hn-gl base", "vector-effect": "non-scaling-stroke" }));
    series.forEach(function (x) {
      var pts = (x.points || []).filter(function (p) { return Array.isArray(p) && num(p[0]); });
      var line = path(pts, w, hgt, r[0], r[1], t0, dt, 2);
      if (line.d) el.appendChild(svg("path", { d: line.d, class: "hn-line " + x.cls, fill: "none", "stroke-width": 1.75, "stroke-linejoin": "round", "vector-effect": "non-scaling-stroke" }));
    });
    return h("div", { class: "hn-chart" }, [head, h("div", { class: "hn-plotwrap" }, [h("span", { class: "hn-peak", text: fmt(r[1]) }), el]),
      h("div", { class: "hn-axis" }, [h("span", { text: clock(t0) }), h("span", { text: clock(t0 + dt) })])]);
  }

  // ------------------------------------------------------------ metrics helpers

  function report() {
    var m = s.data.metrics && s.data.metrics.panels ? s.data.metrics : s.data.summary && s.data.summary.metrics;
    return m && m.panels ? m : null;
  }
  function series(id) { var m = report(), p = m && m.panels[id]; return p && Array.isArray(p.series) ? p.series : []; }
  function has(id) { var m = report(); return !!(m && m.panels[id]); }
  function source(name) { var m = report(); return !!(m && m.sources && m.sources[name]); }
  function panelStale(id) {
    var m = report(), p = m && m.panels[id];
    return !p || !!p.stale || !!s.err.metrics || !Array.isArray(p.series) || !p.series.length || p.series.some(function (x) {
      var a = since(x.sampledAt);
      return a == null || a > 120 || a < -5;
    });
  }
  function sampleAge(ids) {
    var newest = null;
    ids.forEach(function (id) {
      series(id).forEach(function (x) { var a = since(x.sampledAt); if (a != null && (newest == null || a < newest)) newest = a; });
    });
    if (newest == null && s.err.metrics && s.when.metrics) newest = (Date.now() - s.when.metrics) / 1000;
    return newest;
  }
  function metricsStatus() {
    return s.data.metrics ? s.data.metrics.status : s.data.summary && s.data.summary.metrics && s.data.summary.metrics.status;
  }
  function metricsReady() { var st = metricsStatus(); return report() && (st === "ok" || st === "partial"); }
  function metricsPending(icon, label, cls) {
    var st = metricsStatus();
    return card(cls || "", icon, label, [], [s.data.metrics || s.data.summary || s.err.metrics ? muted(state(st)) : skel()]);
  }
  function ipKey(t) {
    var p = String(t).split(".").map(Number);
    var priv = p[0] === 10 || p[0] === 192 && p[1] === 168 || p[0] === 172 && p[1] >= 16 && p[1] < 32;
    return (priv ? 1 : 0) * 1e13 + (p.length === 4 && p.every(isFinite) ? ((p[0] * 256 + p[1]) * 256 + p[2]) * 256 + p[3] : 0);
  }

  // ------------------------------------------------------------ VPN

  function vpnCard(v, full) {
    var sum = s.data.summary, d = v && v.data, q = sum && sum.qbit, many = !!(sum.vpns && sum.vpns.length > 1);
    var vpnAge = since(v.inventoryAt);
    var inventoryStale = !!v.stale || !d || vpnAge == null || vpnAge > 2700 || vpnAge < -15;
    var stale = !!s.err.summary || (!v.live && inventoryStale), hs = null, tone = "";
    if (d) {
      var at = v.inventoryAt ? new Date(v.inventoryAt).getTime() : NaN, hst = d.latestHandshake ? new Date(d.latestHandshake).getTime() : NaN;
      if (isFinite(at) && isFinite(hst)) hs = Math.max(0, (at - hst) / 1000);
      if (num(v.handshakeAgeSeconds)) hs = v.handshakeAgeSeconds;
      tone = !d.interfaceUp ? "crit" : hs == null ? "warn" : hs <= 180 ? "ok" : "warn";
    }
    var handshakeTone = tone;
    var statusTone = {up: "ok", healthy: "ok", ok: "ok", down: "crit", cutoff: "crit", unhealthy: "crit", degraded: "warn", reconnecting: "warn", unknown: "", unavailable: ""};
    if (v.status) tone = statusTone[v.status] || "";
    var status = v.status ? state(v.status) : !d ? "No data" : !d.interfaceUp ? "Interface down" : hs == null ? "No handshake" : hs <= 180 ? "Up" : "Handshake stale";
    var dot = h("span", { class: "net-dot " + (stale ? "" : tone), "aria-hidden": "true" });
    var chips = [chip(status, stale ? "" : tone, v.reason || "VPN status")];
    if (many) chips.push(chip(v.host, "", "Host"));
    if (d && d.interfaceUp) { if (hs != null) chips.push(chip(age(hs), stale ? "" : handshakeTone, "Handshake", "refresh")); }
    else if (d && v.status) chips.push(chip("Interface down", stale ? "" : "crit", "Interface"));
    if (v.live) chips.push(chip("Live", "", "API tunnel checks"));
    if (inventoryStale) chips.push(ageChip(vpnAge));
    var flow = h("span", { class: "net-flow" });
    var rx = series("vpnRx").filter(function (x) { return x.labels && x.labels.name === v.container; })[0];
    var tx = series("vpnTx").filter(function (x) { return x.labels && x.labels.name === v.container; })[0];
    if (source("vpn") && (rx || tx)) {
      if (panelStale("vpnRx") || panelStale("vpnTx")) flow.className += " net-dim";
      flow.appendChild(h("span", { class: "net-cell" }, [h("span", { class: "net-dir", title: "Received", text: "↓" }), spark(rx && rx.points, { zero: true, dot: false }), h("b", { text: bps(rx && rx.value) })]));
      flow.appendChild(h("span", { class: "net-cell" }, [h("span", { class: "net-dir", title: "Sent", text: "↑" }), spark(tx && tx.points, { zero: true, dot: false }), h("b", { text: bps(tx && tx.value) })]));
    }
    if (q && q.status && q.status !== "not configured") {
      var qb = h("span", { class: "net-qbit" }, q.status === "ok"
        ? [chip("qB ↓ " + bytesPs(q.downloadBytesPerSecond), "", "qBittorrent download"), chip("qB ↑ " + bytesPs(q.uploadBytesPerSecond), "", "qBittorrent upload")]
        : [chip("qB —", "", state(q.status))]);
      qb.appendChild(h("button", { class: "net-seed", type: "button", onclick: function (e) { e.preventDefault(); e.stopPropagation(); openSeeding(); } }, ["Seeding"]));
      flow.appendChild(qb);
    }
    var where = d ? [d.country ? h("b", { text: d.country }) : null, d.city ? h("span", { text: d.city }) : null] : [];
    if (!(d && d.exitIp) && (v.status === "down" || v.status === "cutoff") && v.reason) where = [h("span", { text: v.reason })];
    var summary = [
      h("span", { class: "net-vpn-head" }, [dot, h("span", { class: "ops-label" }, [HI.iconNode("shield", "sm"), v.container || "VPN"]), h("span", { class: "net-chips" }, chips)]),
      h("span", { class: "net-ip", text: d && d.exitIp || "—" }),
      h("span", { class: "net-where" }, where), flow];
    var rows = [["Status", stale ? "Stale · " + state(v.status) : state(v.status)], ["Reason", v.reason || "—"],
      ["Container", v.container || "—"], ["Container state", d && d.state || "—"], ["Health", d && d.health || "—"], ["Since", v.since ? HI.ago(v.since) : "—"],
      ["Exit address", d && d.exitIp || "—"], ["Location", d ? [d.country, d.city].filter(Boolean).join(" · ") || "—" : "—"],
      ["Handshake", hs == null ? "Unavailable" : age(hs) + " ago"], ["Endpoint", d && d.endpoint || "—"], ["Org", d && d.org || "—"],
      ["Received", d && d.rxBytes != null ? size(d.rxBytes) : "—"], ["Sent", d && d.txBytes != null ? size(d.txBytes) : "—"],
      ["Collected", v.inventoryAt ? HI.ago(v.inventoryAt) : "—"]];
    if (inventoryStale) rows.push(["Inventory", "Stale · live checks shown where available"]);
    if (many) rows.unshift(["Host", v.host || "—"]);
    if (q && q.status === "ok") rows.push(["qBittorrent", (q.version || "—") + " · " + (q.connectionStatus || "—") + (q.dhtNodes != null ? " · DHT " + q.dhtNodes : "")]);
    var key = "vpn-" + JSON.stringify([v.host || "", v.container || ""]);
    if (full && !(key in open)) open[key] = true;
    var body = [facts(rows)];
    if (Array.isArray(v.dependents)) {
      body.push(h("h3", { class: "hn-vpn-heading", text: "Dependent containers" }));
      body.push(v.dependents.length ? h("ul", { class: "hn-vpn-deps" }, v.dependents.map(function (dep) {
        var attached = dep.attached === true ? "Attached" : dep.attached === false ? "Cut off" : "Attachment unknown";
        return h("li", {}, [h("span", { class: "hn-vpn-dep-name", text: dep.name || "—" }),
          chip(attached, stale ? "" : dep.attached === true ? "ok" : dep.attached === false ? "crit" : ""),
          h("span", { class: "ops-muted", text: (dep.state || "State unavailable") + (dep.startedAt ? " · started " + HI.ago(dep.startedAt) : "") })]);
      })) : muted("No dependent containers"));
    } else body.push(muted("Dependent containers unavailable"));
    var last = v.lastReconnect, fix = v.autofix;
    body.push(h("h3", { class: "hn-vpn-heading", text: "Recovery" }));
    var recovery = [["Last reconnect", last ? (last.at ? HI.ago(last.at) + " · " : "") + (last.actor || "Unknown actor") + " · " + (last.result || "Unknown result") : "No reconnect recorded"]];
    if (last && last.reason) recovery.push(["Reconnect reason", last.reason]);
    if (last && (last.exitIp || last.country)) recovery.push(["Exit after reconnect", [last.exitIp, last.country].filter(Boolean).join(" · ")]);
    recovery.push(["Automatic reconnect", fix ? (fix.state === "excluded" ? "Off for this gateway" : fix.enabled ? "On · after " + fix.afterMinutes + "m unhealthy" : "Off") : "Unavailable"]);
    if (fix) {
      recovery.push(["Recovery state", state(fix.state)]);
      if (fix.reason) recovery.push(["Recovery reason", fix.reason]);
      var cooldown = since(fix.cooldownUntil);
      recovery.push(["Cooldown", cooldown != null && cooldown < 0 ? age(-cooldown) + " remaining" : "None"]);
      recovery.push(["Last automatic run", fix.lastRun ? HI.ago(fix.lastRun) : "No automatic run recorded"]);
    }
    body.push(facts(recovery));
    var allowed = v.reconnectAllowed === true && !!v.container && HI.restartsEnabled(v.host) && !s.err.summary;
    body.push(h("div", { class: "hn-vpn-actions" }, [
      h("button", { class: "btn", type: "button", disabled: !allowed, onclick: function () { HI.vpnReconnect(v.host, v.container); }, text: "Reconnect VPN" }),
      h("span", { class: "ops-muted", text: allowed ? "Preview affected containers before confirming." : "Reconnect unavailable. Check VPN status and actions configuration." })]));
    return details(key, "ops-card ops-wide net-card net-vpn" + (stale ? " net-stale" : ""), summary, body);
  }
  function vpnSection(full) {
    var sum = s.data.summary;
    if (!sum) return card("ops-wide net-vpn", "shield", "VPN", [], [s.err.summary ? muted("Could not load VPN status. Refresh to try again.") : skel(true)]);
    var list = Array.isArray(sum.vpns) && sum.vpns.length ? sum.vpns : [sum.vpn || { stale: true }];
    if (!list[0].data && !list[0].inventoryAt && !list[0].status) return card("ops-wide", "shield", "VPN", [], [muted("No host has reported tunnel facts")]);
    return list.map(function (v) { return vpnCard(v, full); });
  }

  // ------------------------------------------------------------ WAN and quality

  function wanCard() {
    if (!metricsReady()) return metricsPending("trend", "WAN");
    var ids = ["wanDown", "wanUp", "wanDownUtilization", "wanUpUtilization", "wanState"].concat(has("ponRxPower") && series("ponRxPower").length ? ["ponRxPower"] : []);
    var stale = ids.some(panelStale), st = series("wanState")[0], pon = series("ponRxPower")[0];
    var sv = st && st.value, pv = pon && pon.value;
    var chips = [chip(sv === 1 ? "Up" : sv == null ? "—" : "Down", stale || sv == null ? "" : sv === 1 ? "ok" : "crit", "WAN state")];
    if (pon) chips.push(chip(num(pv) ? pv.toFixed(1) + " dBm" : "— dBm", stale || !num(pv) ? "" : pv < -27 || pv > -8 ? "warn" : "", "Optical receive power"));
    if (stale) chips.push(ageChip(sampleAge(ids.filter(panelStale))));
    function rate(id, util, arrow, label) {
      var x = series(id)[0], u = series(util)[0], uv = u && u.value;
      return h("div", { class: "net-rate" + (panelStale(id) ? " net-dim" : "") }, [
        h("span", { class: "ops-label", text: arrow + " " + label }),
        h("span", { class: "ops-number", text: bps(x && x.value) }),
        spark(x && x.points, { zero: true, cls: "wide", w: 160, h: 28, dot: false }),
        h("span", { class: "net-util" }, [h("span", { text: pct(uv) }), num(uv) ? meter(uv) : null])]);
    }
    var body = [h("div", { class: "net-pair" }, [rate("wanDown", "wanDownUtilization", "↓", "Down"), rate("wanUp", "wanUpUtilization", "↑", "Up")])];
    var sections = series("collectionSuccess");
    if (sections.length) {
      var ok = sections.filter(function (x) { return x.value === 1; }).length;
      body.push(details("collectors", "ops-row net-collectors", [h("span", { class: "ops-name", text: "Collectors" }), h("b", { text: ok + "/" + sections.length })],
        [h("span", { class: "net-chips" }, sections.map(function (x) {
          var name = (x.labels || {}).device || (x.labels || {}).section || "?";
          return chip((x.value === 1 ? "✓ " : x.value == null ? "— " : "✕ ") + name, x.value === 1 ? "ok" : x.value == null ? "" : "crit");
        }))]));
    }
    return card(stale ? "net-stale" : "", "trend", "WAN", chips, body);
  }

  function qualityCard() {
    if (!metricsReady()) return metricsPending("pulse", "Quality");
    var rtt = series("pingRtt"), loss = series("pingLoss"), dns = series("dnsLatency"), probes = series("probeUp"), dur = series("probeDuration");
    var by = function (list, label) { var o = {}; list.forEach(function (x) { o[(x.labels || {})[label]] = x; }); return o; };
    var rttBy = by(rtt, "target"), lossBy = by(loss, "target"), durBy = by(dur, "instance");
    var targets = {};
    rtt.concat(loss).forEach(function (x) { var t = (x.labels || {}).target; if (t) targets[t] = true; });
    var rs = source("quality") && panelStale("pingRtt"), ls = source("quality") && panelStale("pingLoss"), ds = source("quality") && panelStale("dnsLatency");
    var body = [];
    function sub(a, b, c) { return h("div", { class: "net-sub" }, [h("span", { text: a }), h("span", { text: b }), h("span", { text: c })]); }
    function row(name, a, b) { return h("div", { class: "net-row" }, [h("bdi", { class: "net-name", dir: "auto", text: name, title: name }), a, b]); }
    function cell(dim, pts, value, opts, extra) {
      return h("span", { class: "net-cell" + (extra || "") + (dim ? " net-dim" : "") }, [spark(pts, opts), h("b", { text: value })]);
    }
    if (source("quality")) {
      body.push(sub("Ping", "RTT", "Loss"));
      var names = Object.keys(targets).sort(function (a, b) { return ipKey(a) - ipKey(b) || (a < b ? -1 : 1); });
      if (!names.length) body.push(muted("—"));
      names.forEach(function (t) {
        var r = rttBy[t], l = lossBy[t], lv = l && l.value, lossy = (l && l.points || []).some(function (p) { return num(p[1]) && p[1] > 0; });
        body.push(row(t, cell(rs, r && r.points, ms(r && r.value)),
          cell(ls, l && l.points, pct(lv), { zero: true, cls: "sm", w: 40 }, " loss" + (ls ? "" : num(lv) && lv > 0 ? " crit" : lossy ? " warn" : ""))));
      });
      body.push(sub("DNS", "", ""));
      if (!dns.length) body.push(muted("—"));
      dns.slice().sort(function (a, b) { return ipKey((a.labels || {}).server) - ipKey((b.labels || {}).server); }).forEach(function (x) {
        body.push(row((x.labels || {}).server || "?", cell(ds, x.points, ms(x.value)), h("span", { class: "net-cell loss" })));
      });
    }
    if (probes.length) {
      body.push(sub("Probes", "Duration", "State"));
      probes.slice(0, 20).forEach(function (x) {
        var inst = (x.labels || {}).instance || "?", d = durBy[inst], up = x.value === 1;
        body.push(row(inst, cell(false, d && d.points, ms(d && d.value)),
          h("span", { class: "net-cell loss" }, [chip(x.value == null ? "—" : up ? "up" : "down", x.value == null ? "" : up ? "ok" : "crit")])));
      });
    }
    if (!body.length) body.push(muted("No ping, DNS or probe metrics. Set the diagnostics prefix in the plugin settings, or run blackbox_exporter."));
    var stale = rs || ls || ds;
    return card(stale ? "net-stale" : "", "pulse", "Quality", stale ? [ageChip(sampleAge(["pingRtt", "pingLoss", "dnsLatency"].filter(panelStale)))] : [], body);
  }

  // ------------------------------------------------------------ VPN redirects

  function redirectsOverviewCard() {
    var sum = s.data.summary, rc = sum && sum.redirects;
    if (!rc || !rc.configured) return null;
    var chips = [chip(rc.active + " active", rc.active > 0 ? "ok" : "", "Verified active DNS + SNI redirects")];
    if (rc.pending > 0) chips.push(chip(rc.pending + " pending", "warn", "Allowlist written; awaiting gateway reload"));
    if (rc.paused > 0) chips.push(chip(rc.paused + " paused", "", "Paused redirects"));
    if (rc.drift > 0) chips.push(chip(rc.drift + " attention", "warn", "Drift, conflict, or disabled rewrites"));
    if (rc.status === "unavailable") chips.push(chip("Unavailable", "crit", "AdGuard Home unreachable"));
    var desc = rc.gateways === 1 ? "Domains rewritten in AdGuard to your VPN SNI proxy." : "Domains rewritten across " + rc.gateways + " VPN SNI-proxy gateways.";
    return h("section", { class: "ops-card ops-wide net-card hn-redir-bar" }, [
      h("div", { class: "hn-redir-bar-inner" }, [
        h("div", { class: "hn-redir-bar-copy" }, [
          h("div", { class: "hn-redir-bar-title" }, [HI.iconNode("globe", "sm"), h("b", { text: "VPN redirects" }), h("span", { class: "net-chips" }, chips)]),
          h("span", { class: "ops-muted", text: desc })
        ]),
        link("vpn", "Manage redirects")
      ])
    ]);
  }

  function redirectStatusChip(rule) {
    if (rule.status === "conflict") return chip("Conflict", "crit", rule.driftReason || "Conflicting AdGuard rewrite");
    if (rule.status === "unavailable") return chip("Unverified", "warn", rule.driftReason || "AdGuard Home is unavailable");
    if (rule.status === "disabled") return chip("Disabled", "warn", rule.driftReason || "AdGuard DNS rewrites are globally disabled");
    if (rule.status === "drift") return chip("Drift", "warn", rule.driftReason || (rule.inAdguard ? "Missing from SNI proxy allowlist" : "Missing from AdGuard rewrites"));
    if (rule.status === "pending") return chip("Pending reload", "warn", rule.driftReason || "Allowlist written; awaiting gateway reload");
    if (rule.status === "active") return chip("Active", "ok", "Routed via " + rule.gatewayName);
    return chip("Paused", "", "Saved but not active in AdGuard or SNI proxy");
  }

  function broaderWildcard(rule) {
    var r = s && s.data.redirects, list = r && Array.isArray(r.redirects) ? r.redirects : [];
    var d = String(rule.domain || "");
    if (!d) return "";
    var isWild = d.indexOf("*.") === 0;
    var base = isWild ? d.slice(2) : d;
    var parts = base.split(".");
    for (var i = 1; i < parts.length - 1; i++) {
      var cand = "*." + parts.slice(i).join(".");
      for (var j = 0; j < list.length; j++) {
        if (list[j].enabled && list[j].gatewayIp === rule.gatewayIp && list[j].domain === cand && list[j].domain !== d) return cand;
      }
    }
    return "";
  }

  function redirectGroups(rules) {
    var order = [], map = Object.create(null);
    rules.forEach(function (r) {
      var name = r.group || "Other";
      if (!map[name]) { map[name] = []; order.push(name); }
      map[name].push(r);
    });
    return order.map(function (name) { return { name: name, items: map[name] }; });
  }

  function openAddRedirectDrawer(opener) {
    if (!s || !s.data.redirects) return;
    var r = s.data.redirects, gws = Array.isArray(r.gateways) ? r.gateways : [];
    if (!gws.length) return;
    var existingGroups = [];
    (r.redirects || []).forEach(function (x) { if (x.group && existingGroups.indexOf(x.group) === -1) existingGroups.push(x.group); });
    var domInput = h("textarea", { id: "hn-redir-domains", class: "hn-redir-input", rows: "4", placeholder: "example.com\n*.example.com", autocomplete: "off", spellcheck: "false" });
    var groupInput = h("input", { id: "hn-redir-group", class: "hn-redir-input", type: "text", maxlength: "64", placeholder: "Streaming (optional)", list: existingGroups.length ? "hn-redir-groups" : null });
    var gwSelect = h("select", { id: "hn-redir-gw", class: "hn-redir-input" }, gws.map(function (g) {
      return h("option", { value: g.ip, text: g.name + " (" + g.ip + ")" });
    }));
    if (s.redirGateway && gws.some(function (g) { return g.ip === s.redirGateway; })) gwSelect.value = s.redirGateway;
    var errBox = h("div", { class: "hn-redir-err", role: "alert", hidden: true });
    var submitBtn = h("button", { class: "btn primary", type: "submit", text: "Add redirect" });
    var cancelBtn = h("button", { class: "btn", type: "button", text: "Cancel", onclick: function () { HI.closeDrawer(); } });
    var formKids = [
      h("h3", { text: "Add VPN redirect" }),
      h("p", { class: "ops-muted", text: "Selected domains are rewritten in AdGuard Home and added to the gateway's SNI proxy allowlist." }),
      h("div", { class: "hn-redir-field" }, [
        h("label", { for: "hn-redir-domains", text: "Domains" }),
        domInput,
        h("span", { class: "hn-redir-help", text: "One per line or comma-separated. Use *.example.com for subdomains." })
      ]),
      h("div", { class: "hn-redir-field" }, [
        h("label", { for: "hn-redir-group", text: "Site group" }),
        groupInput,
        existingGroups.length ? h("datalist", { id: "hn-redir-groups" }, existingGroups.map(function (g) { return h("option", { value: g }); })) : null,
        h("span", { class: "hn-redir-help", text: "Groups related main and CDN domains together in the list." })
      ]),
      h("div", { class: "hn-redir-field" }, [
        h("label", { for: "hn-redir-gw", text: "VPN gateway" }),
        gwSelect
      ]),
      errBox,
      h("div", { class: "actions hn-redir-drawer-actions" }, [cancelBtn, submitBtn])
    ];
    var form = h("form", { class: "hn-redir-form" }, formKids);
    var drawerId = null;
    form.addEventListener("submit", function (e) {
      e.preventDefault();
      var raw = domInput.value.split(/[\n,]+/).map(function (x) { return x.trim(); }).filter(Boolean);
      if (!raw.length) {
        errBox.textContent = "Enter at least one domain such as example.com or *.example.com.";
        errBox.hidden = false;
        domInput.focus();
        return;
      }
      errBox.hidden = true;
      submitBtn.disabled = true;
      submitBtn.textContent = "Adding…";
      var mine = s;
      HI.send(ID, "redirects", "POST", { domains: raw, gatewayIp: gwSelect.value, group: groupInput.value.trim() }, { operator: true }).then(function (ans) {
        if (s === mine) {
          mine.data.redirects = ans;
          mine.when.redirects = Date.now();
          delete mine.err.redirects;
          render();
        }
        if (drawerId != null && HI.drawerExists(drawerId)) HI.closeDrawer();
        HI.toast(raw.length === 1 ? "Redirect added for " + raw[0] : "Added " + raw.length + " redirects", { kind: "ok" });
      }, function (err) {
        if (err && err.unauthorized) return;
        if (err && err.canceled) { submitBtn.disabled = false; submitBtn.textContent = "Add redirect"; return; }
        submitBtn.disabled = false;
        submitBtn.textContent = "Add redirect";
        errBox.textContent = (err && err.message) || "Could not add redirect. Check AdGuard Home and try again.";
        errBox.hidden = false;
      });
    });
    drawerId = HI.openDrawer(form, "Add VPN redirect", opener);
  }

  function openEditRedirectDrawer(rule, opener) {
    if (!s || !s.data.redirects) return;
    var r = s.data.redirects, gws = Array.isArray(r.gateways) ? r.gateways : [];
    if (!gws.length) return;
    var existingGroups = [];
    (r.redirects || []).forEach(function (x) { if (x.group && existingGroups.indexOf(x.group) === -1) existingGroups.push(x.group); });
    var domInput = h("input", { id: "hn-redir-edit-domain", class: "hn-redir-input", type: "text", value: rule.domain, placeholder: "example.com or *.example.com", autocomplete: "off", spellcheck: "false" });
    var groupInput = h("input", { id: "hn-redir-edit-group", class: "hn-redir-input", type: "text", maxlength: "64", value: rule.group || "", placeholder: "Streaming (optional)", list: existingGroups.length ? "hn-redir-edit-groups" : null });
    var gwSelect = h("select", { id: "hn-redir-edit-gw", class: "hn-redir-input" }, gws.map(function (g) {
      return h("option", { value: g.ip, text: g.name + " (" + g.ip + ")" });
    }));
    gwSelect.value = rule.gatewayIp;
    var enabledSw = h("input", { id: "hn-redir-edit-enabled", type: "checkbox", role: "switch", class: "hn-redir-switch", checked: !!rule.enabled });
    var errBox = h("div", { class: "hn-redir-err", role: "alert", hidden: true });
    var submitBtn = h("button", { class: "btn primary", type: "submit", text: "Save changes" });
    var cancelBtn = h("button", { class: "btn", type: "button", text: "Cancel", onclick: function () { HI.closeDrawer(); } });
    var form = h("form", { class: "hn-redir-form" }, [
      h("h3", { text: "Edit VPN redirect" }),
      h("p", { class: "ops-muted", text: "Changes update both AdGuard Home DNS rewrites and the gateway SNI proxy allowlist." }),
      h("div", { class: "hn-redir-field" }, [
        h("label", { for: "hn-redir-edit-domain", text: "Domain" }),
        domInput,
        h("span", { class: "hn-redir-help", text: "Exact hostname or leading wildcard such as *.example.com." })
      ]),
      h("div", { class: "hn-redir-field" }, [
        h("label", { for: "hn-redir-edit-group", text: "Site group" }),
        groupInput,
        existingGroups.length ? h("datalist", { id: "hn-redir-edit-groups" }, existingGroups.map(function (g) { return h("option", { value: g }); })) : null
      ]),
      h("div", { class: "hn-redir-field" }, [
        h("label", { for: "hn-redir-edit-gw", text: "VPN gateway" }),
        gwSelect
      ]),
      h("label", { class: "hn-redir-switch-row", for: "hn-redir-edit-enabled" }, [
        h("span", {}, [
          h("b", { text: "Redirect active" }),
          h("span", { class: "hn-redir-help", text: "Turn off to pause routing without deleting this entry." })
        ]),
        enabledSw
      ]),
      errBox,
      h("div", { class: "actions hn-redir-drawer-actions" }, [cancelBtn, submitBtn])
    ]);
    var drawerId = null;
    form.addEventListener("submit", function (e) {
      e.preventDefault();
      var nextDom = domInput.value.trim();
      if (!nextDom) {
        errBox.textContent = "Enter a domain such as example.com or *.example.com.";
        errBox.hidden = false;
        domInput.focus();
        return;
      }
      errBox.hidden = true;
      submitBtn.disabled = true;
      submitBtn.textContent = "Saving…";
      var mine = s;
      HI.send(ID, "redirects", "PUT", {
        domain: rule.domain,
        newDomain: nextDom,
        gatewayIp: rule.gatewayIp,
        newGatewayIp: gwSelect.value,
        group: groupInput.value.trim(),
        enabled: enabledSw.checked
      }, { operator: true }).then(function (ans) {
        if (s === mine) {
          mine.data.redirects = ans;
          mine.when.redirects = Date.now();
          delete mine.err.redirects;
          render();
        }
        if (drawerId != null && HI.drawerExists(drawerId)) HI.closeDrawer();
        HI.toast("Updated redirect for " + nextDom, { kind: "ok" });
      }, function (err) {
        if (err && err.unauthorized) return;
        if (err && err.canceled) { submitBtn.disabled = false; submitBtn.textContent = "Save changes"; return; }
        submitBtn.disabled = false;
        submitBtn.textContent = "Save changes";
        errBox.textContent = (err && err.message) || "Could not save redirect. Check AdGuard Home and try again.";
        errBox.hidden = false;
      });
    });
    drawerId = HI.openDrawer(form, "Edit VPN redirect", opener);
  }

  function openDeleteRedirectDrawer(rule, opener) {
    var mine = s;
    var wild = broaderWildcard(rule);
    var consequence = "DNS queries for " + rule.domain + " will stop routing through " + rule.gatewayName + " (" + rule.gatewayIp + ") and it will be removed from the SNI proxy allowlist.";
    if (wild) consequence += " Note: " + wild + " is still active on this gateway and may continue matching subdomains.";
    HI.confirmDrawer(
      "Remove redirect for " + rule.domain + "?",
      consequence,
      "Remove redirect",
      "Removing…",
      function () {
        return HI.send(ID, "redirects", "DELETE", { domain: rule.domain, gatewayIp: rule.gatewayIp }, { operator: true }).then(function (ans) {
          if (s === mine) {
            mine.data.redirects = ans;
            mine.when.redirects = Date.now();
            delete mine.err.redirects;
            render();
          }
          HI.toast("Removed redirect for " + rule.domain, { kind: "ok" });
        });
      },
      true,
      opener
    );
  }

  function toggleRedirect(rule, enabled, inputEl, errSlot) {
    var mine = s;
    var hadFocus = document.activeElement === inputEl;
    var focusKey = hadFocus && inputEl.getAttribute ? inputEl.getAttribute("data-hn-focus") : null;
    var fallbackKey = hadFocus && inputEl.getAttribute ? inputEl.getAttribute("data-hn-fallback") : null;
    inputEl.disabled = true;
    errSlot.hidden = true;
    HI.send(ID, "redirects", "PUT", { domain: rule.domain, gatewayIp: rule.gatewayIp, enabled: enabled }, { operator: true }).then(function (ans) {
      if (s === mine) {
        mine.data.redirects = ans;
        mine.when.redirects = Date.now();
        if (ans && ans.status === "unavailable") mine.err.redirects = ans.message || "unavailable";
        else delete mine.err.redirects;
        render(focusKey, fallbackKey);
      }
      HI.toast((enabled ? "Enabled " : "Paused ") + rule.domain, { kind: "ok" });
    }, function (err) {
      if (err && err.unauthorized) return;
      inputEl.disabled = false;
      inputEl.checked = !enabled;
      if (hadFocus && (!document.activeElement || document.activeElement === document.body) && inputEl.isConnected) {
        inputEl.focus({ preventScroll: true });
      }
      if (err && err.canceled) return;
      errSlot.textContent = (err && err.message) || "Could not update redirect.";
      errSlot.hidden = false;
    });
  }

  function syncRedirectsNow(btn) {
    if (!s || s.redirSyncing) return;
    var mine = s;
    var hadFocus = document.activeElement === btn;
    var focusKey = hadFocus && btn.getAttribute ? btn.getAttribute("data-hn-focus") : null;
    var fallbackKey = hadFocus && btn.getAttribute ? btn.getAttribute("data-hn-fallback") : null;
    mine.redirSyncing = true;
    mine.redirNote = "";
    btn.disabled = true;
    btn.textContent = "Syncing…";
    HI.send(ID, "redirects/sync", "POST", {}, { operator: true }).then(function (ans) {
      mine.redirSyncing = false;
      if (s === mine) {
        mine.data.redirects = ans;
        mine.when.redirects = Date.now();
        if (ans && (ans.status === "unavailable" || ans.adguardStatus !== "ok")) mine.err.redirects = ans.message || "unavailable";
        else delete mine.err.redirects;
        render(focusKey, fallbackKey);
      }
      if (!ans || ans.status === "unavailable" || ans.adguardStatus !== "ok") {
        HI.toast("Redirects synced, but AdGuard could not be verified", { kind: "error" });
      } else if (ans.adguardRewritesDisabled) {
        HI.toast("Redirects saved, but AdGuard DNS rewrites are disabled", { kind: "info" });
      } else if (ans.driftCount > 0 || ans.pendingOpsCount > 0) {
        var attn = (ans.driftCount || 0) + (ans.driftCount ? 0 : (ans.pendingOpsCount || 0));
        HI.toast("Sync finished with " + attn + " item(s) still needing attention", { kind: "error" });
      } else if (ans.pendingCount > 0) {
        HI.toast("Redirects saved; waiting for gateway allowlist reload", { kind: "info" });
      } else {
        HI.toast("Redirects synced and verified", { kind: "ok" });
      }
    }, function (err) {
      mine.redirSyncing = false;
      if (err && err.unauthorized) return;
      if (s === mine) {
        if (!(err && err.canceled)) mine.redirNote = (err && err.message) || "Could not sync redirects.";
        render(focusKey, fallbackKey);
      }
    });
  }

  function redirectsCard() {
    var r = s.data.redirects;
    if (!r) return card("ops-wide", "globe", "VPN redirects", [], [s.err.redirects ? muted("Could not load VPN redirects. Refresh to try again.") : skel()]);
    var gws = Array.isArray(r.gateways) ? r.gateways : [];
    var rules = Array.isArray(r.redirects) ? r.redirects : [];
    var chips = [];
    if (r.configured) {
      chips.push(chip(r.activeCount + " active", r.activeCount > 0 ? "ok" : "", "Verified active redirects"));
      if (r.pendingCount > 0) chips.push(chip(r.pendingCount + " pending", "warn", "Allowlist written; awaiting gateway reload"));
      if (r.pausedCount > 0) chips.push(chip(r.pausedCount + " paused", "", "Paused redirects"));
      if (r.driftCount > 0) chips.push(chip(r.driftCount + " attention", "warn", "Out of sync, conflict, or disabled rewrites"));
      else if (r.pendingOpsCount > 0) chips.push(chip(r.pendingOpsCount + " pending sync", "warn", "Unfinished redirect change(s); click Sync now"));
      if (r.adguardStatus === "unavailable") chips.push(chip("AdGuard unavailable", "crit", r.message || "AdGuard Home unreachable"));
    } else {
      chips.push(chip("Not configured", "", "Configure in Admin → Plugins → Network"));
    }

    var headActions = [];
    if (r.configured && (r.driftCount > 0 || r.pendingOpsCount > 0)) {
      var syncBtn = h("button", { class: "btn", type: "button", "data-hn-focus": "redir-sync", "data-hn-fallback": "redir-add", disabled: !!s.redirSyncing, text: s.redirSyncing ? "Syncing…" : "Sync now" });
      syncBtn.addEventListener("click", function () { syncRedirectsNow(syncBtn); });
      headActions.push(syncBtn);
    }
    if (r.configured) {
      var addBtn = h("button", { class: "btn primary", type: "button", "data-hn-focus": "redir-add", text: "Add redirect" });
      addBtn.addEventListener("click", function () { openAddRedirectDrawer(addBtn); });
      headActions.push(addBtn);
    }

    var body = [];
    if (!r.configured) {
      body.push(h("div", { class: "hn-redir-empty" }, [
        h("p", { class: "ops-muted", text: r.message || "Configure AdGuard Home and redirect gateways in Admin → Plugins → Network." }),
        h("button", { class: "btn", type: "button", onclick: function () { HI.go("#/admin/plugins"); }, text: "Open Admin plugins" })
      ]));
    } else {
      if (r.message && r.adguardStatus !== "ok") body.push(HI.notice("warn", r.message));
      (Array.isArray(r.diagnostics) ? r.diagnostics : []).forEach(function (d) { body.push(HI.notice("warn", d)); });
      if (s.redirNote) body.push(HI.notice("warn", s.redirNote));

      // Gateway summary strip + optional filter segmented control when >1 gateway
      body.push(h("div", { class: "hn-redir-gws" }, gws.map(function (g) {
        var mapTone = g.mapStatus === "synced" ? "ok" : g.mapStatus === "drift" || g.mapStatus === "unavailable" || g.mapStatus === "pending" ? "warn" : "";
        var mapLabel = g.mapStatus === "synced" ? "Allowlist reloaded" : g.mapStatus === "pending" ? "Reload pending" : g.mapStatus === "drift" ? "Allowlist drift" : g.mapStatus === "unavailable" ? "Allowlist unavailable" : "DNS only";
        return h("div", { class: "hn-redir-gw" }, [
          h("span", { class: "hn-redir-gw-name" }, [h("b", { text: g.name }), h("span", { class: "hn-redir-gw-ip", text: g.ip })]),
          h("span", { class: "net-chips" }, [
            chip(g.activeCount + " active", g.activeCount > 0 ? "ok" : ""),
            chip(mapLabel, mapTone, g.mapError || "SNI proxy allowlist status")
          ])
        ]);
      })));

      if (gws.length > 1) {
        var filterWrap = h("div", { class: "hn-redir-filter" }, [
          h("div", { class: "seg", role: "group", "aria-label": "Filter by gateway" },
            [{ ip: "", name: "All (" + rules.length + ")" }].concat(gws.map(function (g) { return { ip: g.ip, name: g.name }; })).map(function (opt) {
              var active = (s.redirGateway || "") === opt.ip;
              return h("button", {
                class: "btn" + (active ? " active" : ""),
                type: "button",
                "data-hn-focus": "redir-gw:" + opt.ip,
                "aria-pressed": active ? "true" : "false",
                onclick: function () { s.redirGateway = opt.ip; render(); },
                text: opt.name
              });
            }))
        ]);
        body.push(filterWrap);
      }

      var filtered = s.redirGateway ? rules.filter(function (x) { return x.gatewayIp === s.redirGateway; }) : rules;
      if (!filtered.length) {
        body.push(h("div", { class: "hn-redir-empty" }, [
          muted(s.redirGateway ? "No domains routed through this gateway yet." : "No VPN redirects yet. Add a domain to route it through a configured VPN gateway.")
        ]));
      } else {
        var groups = redirectGroups(filtered);
        groups.forEach(function (grp) {
          var gkey = "redir-grp-" + grp.name;
          if (!(gkey in open)) open[gkey] = true;
          var activeInGroup = grp.items.filter(function (x) { return x.status === "active"; }).length;
          var driftInGroup = grp.items.filter(function (x) { return x.status === "drift" || x.status === "conflict"; }).length;
          var gChips = [chip(activeInGroup + "/" + grp.items.length + " active", activeInGroup === grp.items.length ? "ok" : "")];
          if (driftInGroup > 0) gChips.push(chip(driftInGroup + " attention", "warn"));
          var rows = grp.items.map(function (rule) {
            var rkey = rule.gatewayIp + "|" + rule.domain;
            var errSlot = h("div", { class: "hn-redir-row-err", role: "alert", hidden: true });
            var sw = h("input", {
              type: "checkbox",
              role: "switch",
              class: "hn-redir-switch",
              "data-hn-focus": "redir-sw:" + rkey,
              "data-hn-fallback": "redir-add",
              checked: !!rule.enabled,
              "aria-label": (rule.enabled ? "Pause " : "Enable ") + rule.domain
            });
            sw.addEventListener("change", function () { toggleRedirect(rule, sw.checked, sw, errSlot); });
            var swHit = h("label", { class: "hn-redir-switch-hit" }, [sw]);
            var editBtn = h("button", {
              class: "btn hn-redir-act",
              type: "button",
              "data-hn-focus": "redir-edit:" + rkey,
              "data-hn-fallback": "redir-add",
              "aria-label": "Edit redirect for " + rule.domain,
              text: "Edit"
            });
            editBtn.addEventListener("click", function () { openEditRedirectDrawer(rule, editBtn); });
            var rmBtn = h("button", {
              class: "btn hn-redir-rm",
              type: "button",
              "data-hn-focus": "redir-rm:" + rkey,
              "data-hn-fallback": "redir-add",
              "aria-label": "Remove redirect for " + rule.domain,
              text: "Remove"
            });
            rmBtn.addEventListener("click", function () { openDeleteRedirectDrawer(rule, rmBtn); });
            var metaKids = [
              h("span", { class: "hn-redir-target", text: rule.gatewayName + " · " + rule.gatewayIp }),
              redirectStatusChip(rule)
            ];
            if (rule.driftReason) metaKids.push(h("span", { class: "hn-redir-reason", text: rule.driftReason }));
            return h("div", { class: "hn-redir-row" + (!rule.enabled ? " is-paused" : "") }, [
              h("div", { class: "hn-redir-main" }, [
                h("span", { class: "hn-redir-domain", text: rule.domain, title: rule.domain }),
                h("span", { class: "hn-redir-meta" }, metaKids)
              ]),
              h("div", { class: "hn-redir-ctrls" }, [swHit, editBtn, rmBtn]),
              errSlot
            ]);
          });
          body.push(details(gkey, "hn-redir-group", [
            h("span", { class: "hn-redir-group-name", text: grp.name, title: grp.name }),
            h("span", { class: "net-chips" }, gChips)
          ], rows));
        });
      }
    }

    return h("section", { class: "ops-card ops-wide net-card hn-redir-card" }, [
      h("div", { class: "net-speed-head hn-redir-head" }, [
        h("h2", {}, [HI.iconNode("globe", "sm"), "VPN redirects", h("span", { class: "net-chips" }, chips)]),
        headActions.length ? h("div", { class: "hn-redir-head-actions" }, headActions) : null
      ]),
      h("div", { class: "hn-redir-body" }, body)
    ]);
  }

  // ------------------------------------------------------------ routes

  // A route's target matches a catalog service by IPv4 address and port.
  function addrPort(u) {
    var m = /^(?:https?:\/\/)?((?:\d{1,3}\.){3}\d{1,3}):(\d{1,5})(?:[\/?#].*)?$/.exec(String(u || "").trim());
    return m ? m[1] + ":" + Number(m[2]) : null;
  }
  function routesCard(full) {
    var r = s.data.routes;
    if (!r) return card("ops-wide", "link", "Routes", [], [s.err.routes ? muted("Could not load routes. Refresh to try again.") : skel()]);
    var routes = Array.isArray(r.routes) ? r.routes : [], dns = Array.isArray(r.dns) ? r.dns : [], stale = !!r.stale || !!s.err.routes;
    var catalog = HI.services && HI.services(), list = catalog ? (catalog.groups || []).reduce(function (a, g) { return a.concat(g.services || []); }, []).concat(catalog.missing || []) : [];
    function targetService(target) {
      var want = addrPort(target);
      if (!want) return null;
      for (var i = 0; i < list.length; i++) {
        var urls = [list[i].url].concat(list[i].alt_urls || []);
        for (var j = 0; j < urls.length; j++) if (addrPort(urls[j]) === want) return list[i];
      }
      return null;
    }
    var dnsBy = Object.create(null); dns.forEach(function (d) { var k = String(d.name || "").toLowerCase().replace(/\.$/, ""); (dnsBy[k] || (dnsBy[k] = [])).push(d); });
    var dnsOK = r.cloudflareDns === "ok";
    var chips = [chip(r.status === "ok" ? String(routes.length) : "—")];
    if (!dnsOK && r.cloudflareDns) chips.push(chip(/^needs /.test(r.cloudflareDns) ? r.cloudflareDns : "DNS —", r.cloudflareDns === "not configured" ? "" : "warn", "Cloudflare DNS: " + state(r.cloudflareDns)));
    if (stale && r.status !== "not configured") chips.push(ageChip(since(r.generatedAt) != null && !s.err.routes ? since(r.generatedAt) : s.when.routes ? (Date.now() - s.when.routes) / 1000 : null));
    var sorted = routes.slice().sort(function (a, b) { return a.hostname < b.hostname ? -1 : a.hostname > b.hostname ? 1 : 0; });
    var shown = full ? sorted : sorted.slice(0, 12);
    var rows = shown.map(function (x) {
      var svc = targetService(x.target), records = dnsBy[String(x.hostname || "").toLowerCase()] || [], host = String(x.hostname || "");
      var mark = !dnsOK ? null : records.length ? h("span", { class: "net-mark ok", title: "DNS " + records.map(function (d) { return d.type; }).join(", ") }, [HI.iconNode("check", "sm")]) : h("span", { class: "net-mark", title: "No DNS record", text: "○" });
      var sso = x.sso === true ? h("span", { class: "net-mark ok", title: "SSO" }, [HI.iconNode("lock", "sm")]) : x.sso === false ? h("span", { class: "net-mark warn", title: "No SSO" }, [HI.iconNode("unlock", "sm")]) : null;
      var f = [];
      if (svc) f.push(["Target", String(x.target || "").replace(/^https?:\/\//, "")]);
      if (dnsOK) {
        if (!records.length) f.push(["DNS", "—"]);
        else records.forEach(function (d) { f.push(["DNS " + d.type, d.proxied ? "Proxied" : "DNS only"]); });
      }
      if (x.sso != null) f.push(["SSO", x.sso ? "Yes" : "No"]);
      var head = svc
        ? [HI.serviceIcon(svc), h("span", { class: "ops-name" }, [h("b", { text: svc.name }), h("span", { class: "ops-sub", text: host })])]
        : [h("span", { class: "ico net-glyph" }, [HI.iconNode("link")]), h("span", { class: "ops-name" }, [h("b", { text: host }), h("span", { class: "ops-sub", text: "→ " + x.target })])];
      return details("route-" + host + "-" + x.target, "ops-row net-route", head.concat([mark, sso]),
        [f.length ? facts(f) : null, /^[a-z0-9.-]+$/i.test(host) ? h("a", { href: "https://" + host, target: "_blank", rel: "noopener noreferrer", text: "Open ↗" }) : null]);
    });
    var loose = dns.filter(function (d) { return !d.matchesRoute; });
    var body = rows.length ? rows : [muted(r.status === "ok" ? "—" : state(r.status))];
    if (loose.length) body.push(details("dns-unmatched", "ops-more net-unmatched", [loose.length + " DNS"], loose.map(function (d) {
      return h("div", { class: "net-dnsrow" }, [h("span", { class: "ops-name", text: d.name }), chip(d.type || "DNS"), d.proxied ? chip("proxied") : null]);
    })));
    if (!full && routes.length > shown.length) body.push(h("div", { class: "hn-more" }, [link("routes", "All " + routes.length + " routes")]));
    return card("ops-wide" + (stale ? " net-stale" : ""), "link", "Routes", chips, body);
  }

  // ------------------------------------------------------------ seeding

  function seedingCard() {
    var list = s.data.torrents;
    if (!list) return card("ops-wide", "upload", "Seeding", [], [s.err.torrents ? muted("Could not load seeding activity. Refresh to try again.") : skel()]);
    return card("ops-wide", "upload", "Seeding", list.status === "ok" ? [chip(String(list.count))] : [], [h("div", { class: "net-seeding hn-seedbox" }, seedingBody(list))]);
  }
  // The VPN card's Seeding button reads the list on open only;
  // an answer for a closed or superseded drawer is dropped.
  var seedEpoch = 0;
  function openSeeding() {
    var epoch = ++seedEpoch;
    function show(kids) { HI.openDrawer(h("div", { class: "net-seeding" }, [h("h3", { text: "Seeding" })].concat(kids)), "Seeding"); }
    show([h("div", { class: "empty", text: "Loading…" })]);
    HI.get(ID, "torrents").then(function (list) { if (epoch === seedEpoch) show(seedingBody(list)); },
      function () { if (epoch === seedEpoch) show([h("div", { class: "note", text: "Could not load seeding details. Close this sheet and open it again." })]); });
  }
  function seedingBody(list) {
    if (list.status !== "ok") return [muted(state(list.status))];
    var torrents = Array.isArray(list.torrents) ? list.torrents : [], need = list.requirementSeconds;
    var done = torrents.filter(function (t) { return t.done; }).length;
    var totals = h("div", { class: "seed-totals" }, [
      h("span", {}, [h("b", { text: String(list.count) }), " seeding"]), h("span", {}, [h("b", { text: size(list.totalSizeBytes) })]),
      num(need) ? h("span", {}, [h("b", { text: String(done) }), " done"]) : null,
      h("span", { text: num(need) ? "Target " + span(need) : "No seeding target set" })]);
    if (!torrents.length) return [totals, muted("Nothing seeding")];
    return [totals, h("ul", { class: "seed-list" }, torrents.slice(0, 500).map(function (t) {
      var p = num(need) && need > 0 ? t.seedingSeconds / need * 100 : null;
      return h("li", { class: "seed-row" }, [
        h("div", { class: "seed-head" }, [h("span", { class: "seed-name", text: t.name }),
          num(t.remainingSeconds) ? h("span", { class: "seed-left" + (t.done ? " done" : ""), text: t.done ? "Done" : span(t.remainingSeconds) + " left" }) : h("span", { class: "seed-left", text: bytesPs(t.uploadBytesPerSecond) })]),
        h("div", { class: "seed-facts" }, [h("span", { text: size(t.sizeBytes) }), h("span", { text: "Seeded " + span(t.seedingSeconds) }),
          t.category ? h("span", { text: t.category }) : null]),
        p == null ? null : meter(p)]);
    }))];
  }
  function qbitCard() {
    var q = s.data.summary && s.data.summary.qbit;
    if (!q) return card("", "download", "qBittorrent", [], [s.err.summary ? muted("Could not load qBittorrent status. Refresh to try again.") : skel()]);
    if (q.status !== "ok") return card("", "download", "qBittorrent", [], [muted(state(q.status))]);
    return card("", "download", "qBittorrent", [chip(q.connectionStatus || "—", q.connectionStatus === "connected" ? "ok" : "warn", "Connection")], [
      h("div", { class: "net-pair" }, [
        h("div", { class: "net-rate" }, [h("span", { class: "ops-label", text: "↓ Download" }), h("span", { class: "ops-number", text: bytesPs(q.downloadBytesPerSecond) })]),
        h("div", { class: "net-rate" }, [h("span", { class: "ops-label", text: "↑ Upload" }), h("span", { class: "ops-number", text: bytesPs(q.uploadBytesPerSecond) })])]),
      h("div", { class: "ops-detail" }, [facts([["Version", q.version || "—"], ["DHT nodes", q.dhtNodes != null ? String(q.dhtNodes) : "—"]])])]);
  }

  // ------------------------------------------------------------ traffic

  function trafficSection() {
    var out = [], t = s.data.traffic;
    if (metricsReady() && source("wan")) {
      var down = series("wanDown")[0], up = series("wanUp")[0];
      out.push(card("ops-wide" + (panelStale("wanDown") ? " net-stale" : ""), "trend", "WAN", [], [chart("Internet line", [
        { name: "Down", cls: "c1", points: down && down.points }, { name: "Up", cls: "c2", points: up && up.points }], bps)]));
    }
    if (metricsReady() && source("vpn")) {
      var rx = series("vpnRx")[0], tx = series("vpnTx")[0];
      out.push(card("ops-wide" + (panelStale("vpnRx") ? " net-stale" : ""), "shield", "VPN tunnel", [], [chart("Container traffic", [
        { name: "Received", cls: "c1", points: rx && rx.points }, { name: "Sent", cls: "c2", points: tx && tx.points }], bps)]));
    }
    if (!t) { out.push(card("ops-wide", "network", "Hosts", [], [s.err.traffic ? muted("Could not load traffic history. Refresh to try again.") : skel()])); return out; }
    (t.notes || []).forEach(function (n) { out.push(HI.notice("info", n)); });
    if (t.status === "not configured") { out.push(HI.notice("info", "Prometheus is not configured. Set its URL in Admin → Plugins.")); return out; }
    var fleet = t.fleet || [[], []];
    if ((fleet[0] || []).length + (fleet[1] || []).length) {
      out.push(card("ops-wide", "network", "Fleet", [], [chart("All hosts", [{ name: "Receive", cls: "c1", points: fleet[0] }, { name: "Transmit", cls: "c2", points: fleet[1] }], bytesPs)]));
    }
    var hosts = t.hosts || [];
    if (hosts.length) {
      out.push(card("", "server", "Hosts", [chip(String(hosts.length))], hosts.map(function (x) {
        return details("host-" + x.name, "ops-row hn-host", [
          h("span", { class: "ops-name" }, [h("b", { text: x.name }), (num(x.errors) && x.errors > 0) || (num(x.drops) && x.drops > 0) ? h("span", { class: "ops-sub t-warn", text: (num(x.errors) ? x.errors.toFixed(2) : "0") + " err/s · " + (num(x.drops) ? x.drops.toFixed(2) : "0") + " drop/s" }) : null]),
          h("span", { class: "net-cell" }, [h("span", { class: "net-dir", text: "↓" }), spark(x.receive, { zero: true, dot: false }), h("b", { text: bytesPs(x.rx) })]),
          h("span", { class: "net-cell" }, [h("span", { class: "net-dir", text: "↑" }), spark(x.transmit, { zero: true, dot: false }), h("b", { text: bytesPs(x.tx) })])],
          [chart(x.name, [{ name: "Receive", cls: "c1", points: x.receive }, { name: "Transmit", cls: "c2", points: x.transmit }], bytesPs)]);
      })));
    }
    var cs = t.containers || [];
    if (cs.length) {
      var top = Math.max.apply(null, cs.map(function (c) { return num(c.bytesPerSecond) ? c.bytesPerSecond : 0; })) || 1;
      out.push(card("", "box", "Busiest containers", [], cs.map(function (c) {
        return h("div", { class: "hn-crow" }, [h("bdi", { class: "net-name", dir: "auto", text: c.name, title: c.name }), meter((c.bytesPerSecond || 0) / top * 100), h("b", { text: bytesPs(c.bytesPerSecond) })]);
      })));
    }
    return out;
  }

  // ------------------------------------------------------------ speed test

  var SERVERS = { free: "Free", scaleway: "Scaleway", ovh: "OVH" };
  function server(r) {
    var down = r.downServer || "cloudflare", up = r.upServer || "cloudflare";
    var name = function (k) { return k === "cloudflare" ? "CF" + (r.colo ? " " + r.colo : "") : SERVERS[k] || k; };
    return down === up ? name(down) : "↓ " + name(down) + " · ↑ " + name(up);
  }
  function refusal(r) {
    if (!r || !r.uploadRefused) return "";
    var retry = r.uploadRetryAfter && new Date(r.uploadRetryAfter);
    return "Upload refused" + (retry && isFinite(retry.getTime()) ? " · Retry after " + retry.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" }) : "");
  }
  function speedCell(label, value, unit, cls) {
    return h("div", { class: "net-speed-cell" + (cls ? " " + cls : "") }, [h("div", { class: "net-speed-label", text: label }),
      h("div", { class: "net-speed-num" }, [value, unit ? h("small", { text: unit }) : null])]);
  }
  function speedCard() {
    var btn = h("button", { class: "btn primary", type: "button", title: "Measures from the dashboard server: about 9 seconds of download and 3 of upload. At multi-gigabit speeds one run can move several GB.",
      onclick: startSpeed }, ["Run test"]);
    var body = h("div", { id: "net-speed-body", "aria-live": "polite" });
    s.speedBtn = btn; s.speedBody = body;
    var el = h("section", { class: "ops-card net-speed", "aria-labelledby": "net-speed-h" }, [
      h("div", { class: "net-speed-head" }, [h("h2", { id: "net-speed-h" }, [HI.iconNode("pulse", "sm"), "Internet speed"]), btn]), body]);
    renderSpeed();
    return el;
  }
  function renderSpeed() {
    if (!s || !s.speedBody) return;
    var sp = s.data.speed, body = s.speedBody, btn = s.speedBtn;
    var running = !!(sp && sp.running), cur = sp && sp.current, last = sp && sp.last;
    var hist = sp && Array.isArray(sp.history) ? sp.history : [];
    btn.disabled = running || s.starting || !!(sp && sp.configured === false);
    btn.textContent = running ? "Running…" : "Run test";
    var kids = [];
    if (!sp) {
      kids.push(muted(s.err.speed ? "Could not load speed tests. Refresh to try again." : "Loading…"));
    } else if (sp.configured === false) {
      kids.push(muted(sp.message || "Speed test is not configured"));
    } else {
      var phase = running && cur ? cur.phase : "";
      var pick = function (name, val) { return phase === name ? { v: mbps(cur.mbps), cls: "live" } : { v: mbps(val), cls: running ? "stale" : "" }; };
      var down = pick("download", last && last.down_mbps), up = pick("upload", last && last.up_mbps);
      kids.push(h("div", { class: "net-speed-grid" }, [speedCell("Download", down.v, "Mbps", down.cls), speedCell("Upload", up.v, "Mbps", up.cls),
        speedCell("Ping", phase === "latency" ? "…" : ms(last && last.latency_ms), "", phase === "latency" ? "live" : running ? "stale" : ""),
        speedCell("Jitter", ms(last && last.jitter_ms), "", running ? "stale" : "")]));
      var meta = h("div", { class: "net-speed-meta" });
      if (running) meta.appendChild(chip(PHASES[phase] || "Starting"));
      else if (last) {
        meta.appendChild(chip(age(since(last.time)), "", "Age"));
        meta.appendChild(chip(server(last), "", "Download / upload server"));
        if (last.error) meta.appendChild(chip(last.error, "warn", "Last run"));
        if (last.uploadRefused) meta.appendChild(chip(refusal(last), "warn", last.uploadRetryAfter || ""));
        if (last.download && last.upload && num(last.download.bytes + last.upload.bytes)) meta.appendChild(chip(size(last.download.bytes + last.upload.bytes), "", "Payload used, including warm-up"));
      } else meta.appendChild(muted("No test run yet"));
      if (s.err.speed) meta.appendChild(chip("Unavailable", "warn"));
      kids.push(meta);
      if (hist.length >= 2) kids.push(h("div", {}, [spark(hist.slice().reverse().map(function (r, i) { return [i, r.down_mbps]; }), { w: 300, h: 28, cls: "net-speed-spark" })]));
      if (hist.length) {
        if (s.view === "speedtest" && !("speedtest" in open)) open.speedtest = true;
        var rows = h("div", { class: "ops-detail" });
        var row = function (values, head) {
          return h("div", { class: "net-speed-row" + (head ? " head" : "") }, values.map(function (v) { return h("span", { text: v, title: v }); }));
        };
        rows.appendChild(row(["When", "Down", "Up", "Ping", "Jitter", "Server", "Note"], true));
        hist.forEach(function (r) {
          var key = "speed-" + r.time;
          rows.appendChild(h("details", { class: "net-speed-entry", "data-hn": key, open: !!open[key] }, [
            h("summary", {}, [row([HI.ago(r.time), mbps(r.down_mbps), mbps(r.up_mbps), ms(r.latency_ms), ms(r.jitter_ms), server(r), r.error || refusal(r)])]),
            h("div", { class: "net-speed-extra", text: "Ping " + ms(r.latency_ms) + " · Jitter " + ms(r.jitter_ms) + " · " + server(r) + (r.error ? " · " + r.error : "") + (r.uploadRefused ? " · " + refusal(r) : "") })]));
        });
        kids.push(h("details", { class: "net-speed-hist", "data-hn": "speedtest", open: !!open.speedtest }, [h("summary", { text: "History (" + hist.length + ")" }), rows]));
      }
    }
    if (s.note) kids.push(muted(s.note));
    body.replaceChildren.apply(body, kids);
  }
  function startSpeed() {
    if (!s || s.starting || (s.data.speed && s.data.speed.running)) return;
    var mine = s;
    mine.starting = true; mine.note = "";
    renderSpeed();
    HI.send(ID, "speedtest", "POST", {}).then(function () { }, function (e) {
      if (e && e.unauthorized) return;
      if (e && e.status !== 409) mine.note = e.message || "Could not start the test";
    }).then(function () {
      mine.starting = false;
      if (s === mine) loadSpeed();
    });
  }

  // ------------------------------------------------------------ loading

  function loadSpeed() {
    if (!s) return;
    clearTimeout(s.speedTimer);
    if (!HI.visible() || s.speedCtrl) return;
    var mine = s, ctrl = mine.speedCtrl = new AbortController(), timeout = setTimeout(function () { ctrl.abort(); }, 5000);
    HI.get(ID, "speedtest", ctrl.signal).then(function (v) { mine.data.speed = v; delete mine.err.speed; },
      function (e) { if (!e || e.name !== "AbortError" || HI.visible()) mine.err.speed = "unavailable"; })
      .then(function () {
        clearTimeout(timeout);
        mine.speedCtrl = null;
        if (s !== mine) return;
        renderSpeed();
        if (HI.visible() && mine.data.speed && mine.data.speed.running) mine.speedTimer = setTimeout(loadSpeed, 1000);
      });
  }
  function load() {
    if (!s) return;
    clearTimeout(s.timer);
    if (!HI.visible() || s.loading) return;
    var mine = s, keys = VIEW_LOADS[mine.view] || [];
    var ctrl = mine.ctrl = new AbortController(), timeout = setTimeout(function () { ctrl.abort(); }, 25000);
    if (SPEED_VIEWS[mine.view]) loadSpeed();
    mine.loading = true;
    Promise.all(keys.map(function (key) {
      return HI.get(ID, key, ctrl.signal).then(function (v) {
        mine.data[key] = v;
        mine.when[key] = Date.now();
        if (key === "redirects" && v && v.configured && v.status === "unavailable") {
          mine.err[key] = v.message || "AdGuard Home unavailable";
        } else {
          delete mine.err[key];
        }
      }, function (e) { if (e && e.unauthorized) throw e; if (e && e.name === "AbortError" && !HI.visible()) return; mine.err[key] = (e && e.message) || "unavailable"; });
    })).catch(function () { }).then(function () {
      clearTimeout(timeout);
      mine.loading = false; mine.ctrl = null; mine.at = Date.now();
      if (s !== mine) return;
      render();
      var failed = Object.keys(mine.err).length > 0;
      if (failed && !mine.refreshFailed) {
        mine.refreshFailed = true;
        HI.toast("Network refresh failed", { kind: "error", persistent: true, owner: ID, sub: "Showing last loaded data.", action: { label: "Retry", fn: function () { load(); } } });
      } else if (!failed && mine.refreshFailed) {
        mine.refreshFailed = false;
        if (HI.dismissToast) HI.dismissToast(ID);
      }
      if (HI.visible()) mine.timer = setTimeout(load, REFRESH);
    });
  }
  function onVisible() {
    if (!s) return;
    if (document.hidden) {
      clearTimeout(s.timer); clearTimeout(s.speedTimer);
      return;
    }
    load();
  }
  function onToggle(e) {
    var d = e.target;
    if (d && d.getAttribute && d.getAttribute("data-hn")) open[d.getAttribute("data-hn")] = d.open;
  }

  // ------------------------------------------------------------ rendering

  function stamp() {
    if (!s.at) return null;
    var failed = Object.keys(s.err).length > 0;
    return h("span", { class: "pv-stamp" + (failed ? " stale" : ""), title: new Date(s.at).toLocaleString() + " · refreshes every minute" },
      [(failed ? "Some sources failed · " : "Updated ") + new Date(s.at).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })]);
  }
  function render(restoreFocus, restoreFallback) {
    if (!s) return;
    var main = [], v = s.view;
    if (v === "overview") {
      main = main.concat(vpnSection(false));
      var redirBar = redirectsOverviewCard();
      if (redirBar) main.push(redirBar);
      if (!report() || source("wan")) main.push(wanCard());
      main.push(qualityCard());
      main.push(routesCard(true));
    } else if (v === "vpn") {
      main = main.concat(vpnSection(true));
      main.push(redirectsCard());
      main.push(qbitCard());
    } else if (v === "traffic") {
      main = trafficSection();
    } else if (v === "routes") {
      main.push(routesCard(true));
    } else if (v === "seeding") {
      main.push(qbitCard());
      main.push(seedingCard());
    }
    var activeEl = document.activeElement;
    var inMain = activeEl && s.main && s.main.contains(activeEl) && activeEl.getAttribute;
    var focusKey = inMain ? activeEl.getAttribute("data-hn-focus") : null;
    var fallbackKey = inMain ? activeEl.getAttribute("data-hn-fallback") : null;
    if (!focusKey && restoreFocus && (!activeEl || activeEl === document.body)) {
      focusKey = restoreFocus;
      fallbackKey = restoreFallback || null;
    }
    s.main.replaceChildren.apply(s.main, main);
    if (focusKey) {
      var nodes = s.main.querySelectorAll("[data-hn-focus]"), match = null, fallback = null;
      for (var fi = 0; fi < nodes.length; fi++) {
        var k = nodes[fi].getAttribute("data-hn-focus");
        if (k === focusKey) { match = nodes[fi]; break; }
        if (fallbackKey && k === fallbackKey && !fallback) fallback = nodes[fi];
      }
      var target = match || fallback;
      if (target) target.focus({ preventScroll: true });
    }
    if (v === "overview" && s.ports) HI.ports(s.ports);
    var head = v === "overview" ? h("div") : HI.head(ID, v, stamp());
    s.head.replaceWith(head);
    s.head = head;
  }

  (window.HI_PAGES = window.HI_PAGES || {}).network = {
    show: function (root, ctx) {
      var prev = s;
      if (prev) { clearTimeout(prev.timer); clearTimeout(prev.speedTimer); if (prev.ctrl) prev.ctrl.abort(); if (prev.speedCtrl) prev.speedCtrl.abort(); }
      var view = VIEW_LOADS[ctx.view] ? ctx.view : "overview";
      // Answers carry over between this page's views; each view refreshes its own.
      s = { view: view, data: prev ? prev.data : {}, err: {}, when: prev ? prev.when : {}, at: 0, timer: 0, speedTimer: 0, ctrl: null, speedCtrl: null, loading: false, starting: false, note: "", redirGateway: prev ? prev.redirGateway : "", redirSyncing: false, redirNote: "", refreshFailed: false };
      if (rootEl !== root) {
        if (rootEl) rootEl.removeEventListener("toggle", onToggle, true);
        rootEl = root;
        root.addEventListener("toggle", onToggle, true);
      }
      if (!prev) document.addEventListener("visibilitychange", onVisible);
      s.head = h("div");
      s.main = h("div", { class: "net" + (view === "traffic" || view === "seeding" ? " hn-one" : "") });
      s.ports = h("div", { class: "hn-ports" });
      var kids = [s.head];
      if (SPEED_VIEWS[view]) kids.push(speedCard());
      kids.push(s.main);
      if (view === "overview") kids.push(s.ports);
      root.replaceChildren(h("section", { id: "panel-network" }, kids));
      if (view === "overview") HI.ports(s.ports);
      render();
      load();
    },
    hide: function () {
      if (!s) return;
      clearTimeout(s.timer); clearTimeout(s.speedTimer);
      if (s.refreshFailed && HI.dismissToast) HI.dismissToast(ID);
      if (s.ctrl) s.ctrl.abort();
      if (s.speedCtrl) s.speedCtrl.abort();
      document.removeEventListener("visibilitychange", onVisible);
      if (rootEl) rootEl.removeEventListener("toggle", onToggle, true);
      rootEl = null;
      s = null;
    }
  };
})();

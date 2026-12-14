// bilge-pump console progressive enhancement. Everything works without JS;
// this adds confirmations, copy buttons, local times, conditional form
// sections and live job logs over Server-Sent Events.
(function () {
  "use strict";

  // Confirm destructive actions: <form data-confirm="..."> or <button data-confirm>.
  document.addEventListener("submit", function (e) {
    var f = e.target;
    var btn = e.submitter;
    var msg = (btn && btn.getAttribute("data-confirm")) || f.getAttribute("data-confirm");
    if (msg && !window.confirm(msg)) { e.preventDefault(); }
  }, true);

  // Copy buttons: <button data-copy="#elementId">.
  document.addEventListener("click", function (e) {
    var b = e.target.closest("[data-copy]");
    if (!b) { return; }
    var el = document.querySelector(b.getAttribute("data-copy"));
    if (!el || !navigator.clipboard) { return; }
    navigator.clipboard.writeText(el.textContent.trim()).then(function () {
      var old = b.textContent; b.textContent = "Copied"; setTimeout(function () { b.textContent = old; }, 1500);
    });
  });

  // Render <time datetime> in the browser's local zone.
  function localTimes(root) {
    root.querySelectorAll("time[datetime]").forEach(function (t) {
      var d = new Date(t.getAttribute("datetime"));
      if (!isNaN(d)) { t.title = t.getAttribute("datetime"); t.textContent = d.toLocaleString(); }
    });
  }
  localTimes(document);

  // Conditional sections: <select data-toggle="name"> shows [data-when-name="value"].
  document.querySelectorAll("[data-toggle]").forEach(function (sel) {
    var name = sel.getAttribute("data-toggle");
    function apply() {
      var v = sel.value;
      document.querySelectorAll("[data-when-" + name + "]").forEach(function (el) {
        var want = el.getAttribute("data-when-" + name).split(",");
        el.hidden = want.indexOf(v) < 0;
      });
    }
    sel.addEventListener("change", apply);
    apply();
  });

  // Live job log.
  var log = document.getElementById("live-log");
  if (log && window.EventSource && log.getAttribute("data-done") !== "true") {
    var job = log.getAttribute("data-job");
    var after = log.getAttribute("data-after") || "0";
    var es = new EventSource("/api/v1/jobs/" + encodeURIComponent(job) + "/stream?after=" + encodeURIComponent(after));
    var empty = log.querySelector(".empty");
    es.addEventListener("job", function (m) {
      var e; try { e = JSON.parse(m.data); } catch (_) { return; }
      if (empty) { empty.remove(); empty = null; }
      var row = document.createElement("div");
      row.className = "ev " + (e.level || "info");
      var t = document.createElement("span"); t.className = "t";
      t.textContent = new Date(e.time).toLocaleTimeString();
      var l = document.createElement("span"); l.className = "lvl"; l.textContent = e.level;
      var msg = document.createElement("span");
      msg.textContent = (e.unitKey ? "[" + e.unitKey + "] " : "") + e.message;
      row.appendChild(t); row.appendChild(l); row.appendChild(msg);
      var stick = log.scrollTop + log.clientHeight >= log.scrollHeight - 30;
      log.appendChild(row);
      if (stick) { log.scrollTop = log.scrollHeight; }
    });
    es.addEventListener("done", function () {
      es.close();
      setTimeout(function () { window.location.reload(); }, 800);
    });
    es.onerror = function () { /* EventSource reconnects automatically with Last-Event-ID */ };
  }
})();

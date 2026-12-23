// The log page's only script: fetch
// the log in parts from log.json every 2 seconds and add it as text,
// never as HTML, until the server says it is complete.
"use strict";
(function () {
  const pre = document.getElementById("log");
  const status = document.getElementById("log-status");
  if (!pre) {
    return;
  }
  const src = pre.dataset.src;
  let offset = 0;

  async function poll() {
    let more = false;
    try {
      const res = await fetch(src + "?offset=" + offset, { credentials: "same-origin", cache: "no-store" });
      if (!res.ok) {
        status.textContent = "Could not read the log (" + res.status + "). Reload the page.";
        return;
      }
      const d = await res.json();
      if (d.data) {
        pre.append(document.createTextNode(d.data));
      }
      more = d.next_offset > offset;
      offset = d.next_offset;
      if (d.truncated) {
        status.textContent = "The log was truncated because it exceeded the size limit.";
      }
      if (d.complete) {
        status.textContent = (status.textContent ? status.textContent + " " : "") + "(finished)";
        return;
      }
    } catch (e) {
      status.textContent = "Could not read the log. Reload the page.";
      return;
    }
    // Read on at once while there is more; otherwise wait.
    setTimeout(poll, more ? 0 : 2000);
  }
  poll();
})();

// The UI's only script, on the run page: fetch each log that is open
// in parts from its log.json every 2 seconds and add it as text,
// never as HTML, until the server says it is complete. A closed log is
// fetched once it is opened.
// While the run moves on by itself (data-live), the page is loaded again
// when the run's status is no longer data-run-status, for the next phase's
// log or the buttons. It is never reloaded while the run waits for
// someone, so that no comment being written is lost.
"use strict";
function show(box) {
  const pre = box.querySelector(".log");
  const status = box.querySelector(".log-status");
  const src = pre.dataset.src;
  const runStatus = pre.dataset.runStatus;
  const live = "live" in pre.dataset;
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
      if (live && d.run_status !== runStatus) {
        location.reload();
        return;
      }
      if (d.data) {
        // Follow the end of a running phase's log, unless scrolled away.
        const follow = live && pre.scrollHeight - pre.scrollTop - pre.clientHeight < 40;
        pre.append(document.createTextNode(d.data));
        if (follow) {
          pre.scrollTop = pre.scrollHeight;
        }
      }
      more = d.next_offset > offset;
      offset = d.next_offset;
      if (d.truncated) {
        status.textContent = "The log was truncated because it exceeded the size limit.";
      }
      // A live run's status changes shortly after its phase's log ends.
      if (d.complete && !live) {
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
}

for (const box of document.querySelectorAll("details.runlog")) {
  let started = false;
  const start = function () {
    if (box.open && !started) {
      started = true;
      show(box);
    }
  };
  box.addEventListener("toggle", start);
  start();
}

// Every page works without this script. It only keeps a page up to date that
// is left open: it loads the page again and replaces the part that changes.
"use strict";

const live = document.querySelector("[data-live]");
if (live) {
  const every = Number(live.dataset.live) * 1000;
  let part = live;

  const update = async () => {
    if (!document.hidden) {
      try {
        const answer = await fetch(location.pathname, { headers: { Accept: "text/html" } });
        if (new URL(answer.url).pathname !== location.pathname) {
          location.replace(answer.url); // the run goes on somewhere else
          return;
        }
        if (answer.ok) {
          const next = new DOMParser().parseFromString(await answer.text(), "text/html").querySelector("[data-live]");
          if (next && next.innerHTML !== part.innerHTML && !part.contains(document.activeElement)) {
            part.replaceWith(next);
            part = next;
          }
        }
      } catch {
        // offline: try again next time
      }
    }
    setTimeout(update, every);
  };
  setTimeout(update, every);
}

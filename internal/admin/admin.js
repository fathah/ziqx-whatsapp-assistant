const expiry = Number(document.body.dataset.expires);
const clock = document.getElementById("session-clock");
if (expiry && clock) {
  const updateClock = () => {
    const seconds = Math.max(0, expiry - Math.floor(Date.now() / 1000));
    clock.textContent = `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, "0")} left`;
    if (!seconds) location.replace("/");
  };
  updateClock();
  setInterval(updateClock, 1000);
}

const qr = document.getElementById("qr");
const qrStatus = document.getElementById("qr-status");
if (qr && qrStatus) {
  let seenCode = false;
  qr.addEventListener("load", () => {
    seenCode = true;
    qr.hidden = false;
    qrStatus.hidden = true;
  });
  qr.addEventListener("error", () => {
    if (seenCode) location.replace("/");
  });
  const refreshCode = () => { qr.src = `/pair.png?t=${Date.now()}`; };
  refreshCode();
  setInterval(refreshCode, 5000);
}

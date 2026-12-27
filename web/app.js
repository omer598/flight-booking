"use strict";

const POLL_MS = 1000;
const OPEN = ["created", "held"];
const ENDED = ["confirmed", "failed", "expired", "cancelled"];
const LABELS = {
  created: "Choosing seats", held: "Seats on hold", paying: "Paying",
  confirmed: "Confirmed", failed: "Payment failed", expired: "Expired", cancelled: "Cancelled",
};

const $ = (id) => document.getElementById(id);

let flights = [];
let order = null;
let clockOffset = 0; // server time minus browser time, in milliseconds
let busy = false;    // a change is being sent
let version = 0;     // grows with every change, so that older replies can be dropped
let pollTimer;

async function api(method, path, body) {
  let response;
  try {
    response = await fetch("/api" + path, {
      method,
      headers: body ? { "Content-Type": "application/json" } : {},
      body: body && JSON.stringify(body),
    });
  } catch {
    throw new Error("Cannot reach the server. Check your connection.");
  }
  const data = await response.json().catch(() => ({}));
  if (!response.ok) {
    const error = new Error(data.error?.message ?? "Something went wrong.");
    error.code = data.error?.code;
    error.seats = data.error?.seats;
    throw error;
  }
  return data;
}

function showAlert(message) {
  $("alert").textContent = message ?? "";
  $("alert").hidden = !message;
}

const money = (cents) => new Intl.NumberFormat("en-US", { style: "currency", currency: "USD" }).format(cents / 100);
const when = (iso) => new Date(iso).toLocaleString("en-GB", { dateStyle: "medium", timeStyle: "short", timeZone: "UTC" });

function setOrder(next) {
  clockOffset = Date.parse(next.serverTime) - Date.now();
  order = next;
  renderOrder();
}

// change sends one change at a time and shows its result.
async function change(send) {
  if (busy) return;
  const { orderId } = order;
  const left = () => order?.orderId !== orderId; // the customer moved to another page
  busy = true;
  version++;
  showAlert();
  renderOrder();
  try {
    const next = await send();
    if (!left()) setOrder(next);
  } catch (error) {
    if (!left()) showAlert(error.code === "SeatsUnavailable" && error.seats
      ? `Someone else just took ${error.seats.join(", ")}. Your seats have not changed.`
      : error.message);
  } finally {
    version++;
    busy = false;
    poll();
  }
}

// poll refreshes the order and the seat map, then schedules the next round
// unless the order has ended.
async function poll() {
  clearTimeout(pollTimer);
  if (!order) return;
  const { orderId, flightId } = order;
  const asked = version;
  try {
    const nextOrder = await api("GET", `/orders/${orderId}`);
    const seats = await api("GET", `/flights/${flightId}/seats`);
    if (asked !== version || order?.orderId !== orderId) return;
    setOrder(nextOrder);
    renderSeats(seats);
    if ($("alert").dataset.connection) showConnection(true);
  } catch (error) {
    if (asked !== version) return;
    showConnection(false, error.message);
  }
  if (!ENDED.includes(order.status)) {
    clearTimeout(pollTimer);
    pollTimer = setTimeout(poll, POLL_MS);
  }
}

function showConnection(ok, message) {
  if (ok) {
    delete $("alert").dataset.connection;
    showAlert();
  } else {
    $("alert").dataset.connection = "lost";
    showAlert(`${message} Retrying.`);
  }
}

// loadFlights redraws the list only if it changed, so as not to pull a button
// from under the customer's mouse or keyboard.
async function loadFlights() {
  const next = await api("GET", "/flights");
  if (JSON.stringify(next) === JSON.stringify(flights)) return;
  flights = next;
  renderFlights();
}

function renderFlights() {
  $("flight-list").replaceChildren(...flights.map((flight) => {
    const item = document.createElement("li");
    const part = (className, text) => {
      const span = document.createElement("span");
      span.className = className;
      span.textContent = text;
      return span;
    };
    const button = document.createElement("button");
    button.textContent = "Choose seats";
    button.setAttribute("aria-label", `Choose seats to ${flight.to}, ${flight.id}`);
    button.addEventListener("click", async () => {
      button.disabled = true;
      showAlert();
      try {
        const created = await api("POST", "/orders", { flightId: flight.id });
        location.hash = created.orderId; // opens the order through hashchange
      } catch (error) {
        showAlert(error.message);
      } finally {
        button.disabled = false;
      }
    });
    item.append(
      part("route", `${flight.from} to ${flight.to}`),
      part("when", `${flight.id}, ${when(flight.departure)}`),
      part("price", `Seats from ${money(Math.min(...flight.cabins.map((cabin) => cabin.seatPriceCents)))}`),
      button,
    );
    return item;
  }));
}

const cabinOf = (seatId) => {
  const row = parseInt(seatId, 10);
  return order.fares.cabins.find((cabin) => cabin.firstRow <= row && row <= cabin.lastRow);
};

function renderSeats(seats) {
  const map = $("seats");
  if (map.children.length === 0) {
    let current;
    seats.forEach((seat, i) => {
      const cabin = cabinOf(seat.id);
      if (cabin && cabin !== current) {
        const heading = document.createElement("span");
        heading.className = "cabin-name";
        heading.textContent = `${cabin.name}, ${money(cabin.seatPriceCents)}`;
        map.append(heading);
        current = cabin;
      }
      if (i % 6 === 3) {
        const row = document.createElement("span");
        row.className = "row";
        row.textContent = parseInt(seat.id, 10);
        map.append(row);
      }
      const button = document.createElement("button");
      button.type = "button";
      button.dataset.id = seat.id;
      button.textContent = seat.id;
      button.addEventListener("click", () => toggleSeat(button));
      map.append(button);
    });
  }
  for (const seat of seats) {
    map.querySelector(`[data-id="${seat.id}"]`).dataset.status = seat.status;
  }
  paintSeats();
}

function paintSeats() {
  const canChange = OPEN.includes(order.status) && !busy;
  for (const button of $("seats").querySelectorAll("button")) {
    const mine = order.seats.includes(button.dataset.id);
    // A held seat that is not in our order belongs to someone else, or to us a
    // moment ago; the next poll tells.
    const status = mine ? "mine" : button.dataset.status;
    button.className = `seat ${status}`;
    button.setAttribute("aria-pressed", mine);
    // Not the disabled attribute, which would drop keyboard focus on every change.
    button.setAttribute("aria-disabled", !(canChange && (mine || status === "available")));
    const cabin = cabinOf(button.dataset.id);
    button.setAttribute("aria-label", [
      button.dataset.id, { mine: "yours", held: "on hold", sold: "sold" }[status] ?? "free",
      ...(cabin ? [cabin.name, money(cabin.seatPriceCents)] : []),
    ].join(", "));
  }
}

function toggleSeat(button) {
  if (button.getAttribute("aria-disabled") === "true") return;
  const id = button.dataset.id;
  const seats = order.seats.includes(id) ? order.seats.filter((s) => s !== id) : [...order.seats, id];
  button.dataset.status = "available"; // if we just gave it back
  change(() => api("PUT", `/orders/${order.orderId}/seats`, { seats }));
}

function renderBags() {
  const list = $("bag-list");
  const { bags } = order.fares;
  if (list.children.length === 0) {
    list.append(...bags.map((bag) => {
      const item = document.createElement("li");
      const name = document.createElement("span");
      name.textContent = `${bag.name}, ${money(bag.priceCents)}`;
      const count = document.createElement("output");
      count.dataset.bag = bag.id;
      const step = (by, sign, verb) => {
        const button = document.createElement("button");
        button.type = "button";
        button.dataset.bag = bag.id;
        button.dataset.step = by;
        button.textContent = sign;
        button.setAttribute("aria-label", `${verb} ${bag.name}`);
        button.addEventListener("click", () => {
          if (button.getAttribute("aria-disabled") === "true") return;
          const next = { ...order.bags, [bag.id]: (order.bags[bag.id] ?? 0) + by };
          change(() => api("PUT", `/orders/${order.orderId}/bags`, { bags: next }));
        });
        return button;
      };
      item.append(name, step(-1, "\u2212", "Remove"), count, step(1, "+", "Add"));
      return item;
    }));
  }
  const canChange = order.status === "held" && !busy;
  for (const bag of bags) {
    const count = order.bags[bag.id] ?? 0;
    const id = CSS.escape(bag.id);
    list.querySelector(`output[data-bag="${id}"]`).textContent = count;
    // Not the disabled attribute, which would drop keyboard focus.
    list.querySelector(`button[data-bag="${id}"][data-step="-1"]`).setAttribute("aria-disabled", !(canChange && count > 0));
    list.querySelector(`button[data-bag="${id}"][data-step="1"]`)
      .setAttribute("aria-disabled", !(canChange && count < bag.maxPerSeat * order.seats.length));
  }
  const open = OPEN.includes(order.status);
  const chosen = bags.filter((bag) => order.bags[bag.id]).map((bag) => `${order.bags[bag.id]} × ${bag.name}`);
  $("bags").hidden = !open || bags.length === 0;
  $("bags-row").hidden = open || chosen.length === 0;
  $("chosen-bags").textContent = chosen.join("; ");
}

function renderOrder() {
  $("order").dataset.status = order.status;
  $("status").textContent = LABELS[order.status];
  $("message").textContent = order.message;
  $("chosen").textContent = order.seats.join(", ") || "None";
  $("total").textContent = money(order.totalCents);
  $("order-id").textContent = order.orderId;
  $("attempt-row").hidden = order.paymentAttempt === 0;
  $("attempt").textContent = `${order.paymentAttempt} of ${order.maxPaymentAttempts}`;
  $("payment").hidden = !OPEN.includes(order.status);
  $("pay").disabled = busy || order.status !== "held";
  $("again").hidden = !ENDED.includes(order.status);
  renderTimer();
  renderBags();
  paintSeats();
}

function renderTimer() {
  if (!order) return;
  const timer = $("timer");
  const left = order.expiresAt ? Date.parse(order.expiresAt) - (Date.now() + clockOffset) : null;
  const seconds = Math.max(0, Math.ceil(left / 1000));
  timer.hidden = ENDED.includes(order.status);
  timer.textContent = left === null ? "--:--"
    : `${String(Math.floor(seconds / 60)).padStart(2, "0")}:${String(seconds % 60).padStart(2, "0")}`;
  timer.classList.toggle("urgent", left !== null && seconds <= 60);
  $("timer-label").textContent = {
    created: "The timer starts with your first seat",
    held: "Your seats are held for",
    paying: "Timer stopped. Your seats stay yours while you pay",
  }[order.status] ?? "";
}

// The address holds the order ID, so reloading the page returns to the order.
async function route() {
  clearTimeout(pollTimer);
  version++;
  order = null;
  showAlert();
  const orderId = location.hash.slice(1);
  const asked = version;
  $("booking").hidden = true;
  $("flights").hidden = Boolean(orderId);
  if (!orderId) {
    try {
      await loadFlights();
    } catch (error) {
      if (asked === version) showAlert(error.message);
    }
    return;
  }

  try {
    const found = await api("GET", `/orders/${encodeURIComponent(orderId)}`);
    if (asked !== version) return;
    const known = () => flights.find((f) => f.id === found.flightId);
    if (!known()) await loadFlights().catch(() => {}); // the order works without them
    if (asked !== version) return;
    const flight = known(); // none if it is no longer on sale
    $("route").textContent = flight ? `${flight.from} to ${flight.to}` : `Flight ${found.flightId}`;
    $("departure").textContent = flight ? `${flight.id}, ${when(flight.departure)}` : "";
    $("seats").replaceChildren();
    $("bag-list").replaceChildren();
    $("payment").reset();
    setOrder(found);
    $("booking").hidden = false;
    poll();
  } catch (error) {
    if (asked !== version) return;
    $("flights").hidden = false;
    showAlert(error.message);
    loadFlights().catch(() => {});
  }
}

$("payment").addEventListener("submit", (event) => {
  event.preventDefault();
  const code = $("code").value;
  change(() => api("POST", `/orders/${order.orderId}/payment`, { code }));
});
$("again").addEventListener("click", () => { location.hash = ""; });
$("home").addEventListener("click", (event) => { event.preventDefault(); location.hash = ""; });
window.addEventListener("hashchange", route);
setInterval(renderTimer, 250);

route();

# Flight Booking System

Book seats on a flight: choose them, hold them for 15 minutes, and pay with a 5-digit code. Seats are priced by cabin, and bags can be added. Go, Temporal and PostgreSQL, with a small web app.

## Running

### With Docker

```bash
docker compose up --build
```

Bookings and flights survive `docker compose down`. To erase them too, add `-v`. If a port is taken, set `APP_PORT` or `TEMPORAL_UI_PORT`.

### Without Docker

Needs Go 1.27 and the [Temporal CLI](https://docs.temporal.io/cli). In three terminals:

```bash
temporal server start-dev --db-filename temporal.db
```

```bash
go run ./cmd/worker
```

```bash
go run ./cmd/server
```

This sells the demo flights and keeps charges in the worker's memory, so a crash can forget a charge. To avoid that, set `DATABASE_URL` for both the server and the worker, for example `postgres://user:password@localhost:5432/flights`.

### Using it

Open http://localhost:8080. Any five digits work as a payment code. The Temporal UI is at http://localhost:8233.

### Settings

All settings, with their defaults and meaning, are in [config/config.yaml](config/config.yaml), which is compiled into both programs. There are two ways to change one without a rebuild; a variable wins over a file, and a file over the defaults:

- **An environment variable** named after the setting: `hold.duration` is `HOLD_DURATION`.
- **A file of your own** with only the settings that differ: `CONFIG_FILE=my.yaml go run ./cmd/server`.

Some to try. All but the last two also work in front of `docker compose up`:

| Variable | Program | Use |
|---|---|---|
| `HOLD_DURATION=30s` | server | See a hold expire |
| `PAYMENT_FAILURE_RATE=1` | worker | See a failed order |
| `PAYMENT_DELAY=11s` | worker | See the 10-second timeout |
| `LOG_LEVEL=debug` | both | Log page polling and Temporal details |
| `PAYMENT_MAX_ATTEMPTS=5` | server | Allow more payment attempts |
| `DATABASE_URL=postgres://...` | both | Keep flights and charges in PostgreSQL |

A program refuses to start with a setting that is unknown, has no unit, or makes no sense.

### Changing flights and prices

In a new database, the server creates the tables and adds the demo flights. After that the database is yours to edit, and changes show at once:

```bash
docker compose exec db psql -U flights
```

```sql
WITH flight AS (
    INSERT INTO flights (number, origin, destination, departure)
    VALUES ('LX257', 'Tel Aviv', 'Zurich', now() + interval '30 days') RETURNING id
), seats AS (                       -- rows, price in cents
    INSERT INTO cabins SELECT id, 'Business', 1, 3, 72000 FROM flight UNION ALL SELECT id, 'Economy', 4, 20, 19900 FROM flight
)                                   -- price in cents, at most 2 per seat
INSERT INTO bags SELECT id, 'checked', 'Checked bag, 23 kg', 4500, 2 FROM flight;
```

A flight here is one departure, and the database gives it an ID. A number such as `LX257` flies on many days, so it does not say which seats are meant. The same number cannot depart twice at the same time.

A new price applies to new orders. A flight's rows are fixed once someone has opened it, since seats may be sold by then.

## Architecture

```mermaid
flowchart TD
    Web[Web app] -->|HTTP, polls every second| API[REST server]
    API -->|flights and prices| D[(PostgreSQL)]
    P -->|charges| D
    API -->|start / update / query| T[Temporal server]
    T <-->|tasks| W
    subgraph W[Worker]
        O["Order workflow (one per order)<br/>hold timer, payment, status"]
        F["Flight workflow (one per flight)<br/>who has each seat"]
        A["Activities"]
        O --> A
        A -->|update| F
        A --> P["Simulated payment provider"]
    end
```

```mermaid
stateDiagram-v2
    [*] --> created
    created --> held: choose seats
    held --> held: change seats, timer restarts
    held --> created: give all seats back
    created --> expired: 15 min idle
    held --> expired: 15 min
    held --> paying: valid code
    paying --> confirmed: paid, seats sold
    paying --> failed: 3 failed attempts
```

An operator can also cancel an open order's workflow, which releases its seats.

| Path | Contents |
|---|---|
| `config` | All settings, and how they are loaded |
| `internal/inventory` | Seat rules, and the flight workflow that guards them |
| `internal/order` | Order workflow, its activities, payment steps |
| `internal/payment` | Simulated payment provider |
| `internal/payment/postgres` | Its charges in PostgreSQL |
| `internal/booking` | Temporal client calls behind the API |
| `internal/api` | HTTP handlers |
| `internal/catalog` | Flights, seat and bag prices |
| `internal/catalog/postgres` | The catalog in PostgreSQL, with its schema |
| `internal/errs` | Adds location and arguments to errors |
| `internal/logging` | Log setup |
| `internal/safe` | Panic recovery for goroutines |
| `web` | Web app, compiled into the server |

## API

| Request | Body | Success |
|---|---|---|
| `GET /api/flights` | | 200 |
| `GET /api/flights/{id}/seats` | | 200 |
| `POST /api/orders` | `{"flightId": "c3e348b5-..."}`, an `id` from the list of flights | 201 |
| `GET /api/orders/{id}` | | 200 |
| `PUT /api/orders/{id}/seats` | `{"seats": ["4A", "4B"]}`, the complete selection | 200 |
| `PUT /api/orders/{id}/bags` | `{"bags": {"checked": 2}}`, the complete baggage | 200 |
| `POST /api/orders/{id}/payment` | `{"code": "12345"}` | 202, result shows in the order |

`POST /api/orders` sets a cookie, and the other order requests need it. With `curl`, add `-c jar.txt -b jar.txt` to each request. Without it, the order is "not found".

Errors look like `{"error": {"code": "SeatsUnavailable", "message": "...", "seats": ["4A"]}}`.

## Design decisions

**Seats live in one Temporal workflow per flight.** It handles one request at a time, so a seat cannot be booked twice, and no second copy of the seats has to be kept in sync. When its history grows long, it continues as new with the same seats. The cost is that all requests for one flight go through one workflow, which limits throughput per flight.

**Updates to a flight queue in the worker, five at a time.** Temporal refuses more than 10 waiting updates to one workflow, and the SDK then backs off for longer each time, so some customers waited for seconds while the flight was idle. The queue is per worker: with more than two, the limit can be reached again, and requests are then slower but not lost. The worker also raises its number of pollers with the load, since the default leaves a crowd of new orders waiting for their first turn.

**PostgreSQL holds what is for sale, Temporal holds what was sold.** An order copies its flight's prices when it starts. A price change therefore never surprises a customer halfway, and open orders can be changed even while the database is down. The database itself refuses mistakes such as one row in two cabins.

**Orders own the timer; flights know nothing about time.** An order talks to its flight through an activity, because the Go SDK has no update from one workflow to another. These activities retry until they get a definite answer and reuse one request ID, so a lost reply cannot leave seats held by an order that thinks it has none.

**An order is charged once, whatever crashes.** Temporal repeats an activity whose result it never heard, so a worker that dies right after charging causes a second request. The charge is a row with the order ID as its primary key, so the database refuses to record it twice, whichever worker asks. The server and the workers keep nothing in memory that matters. While the database is down, a payment waits with its seats held, and finishes when the database returns.

**Payment attempts are a loop in the workflow, not a `RetryPolicy`.** Temporal hides an activity's retries from its workflow, and customers should see "attempt 2 of 3". Each attempt is a separate activity with a 10-second timeout.

**An order copies its rules when it is created.** The hold time and the payment rules travel in the workflow's input. Workflow code must not read settings: when Temporal replays an order, it has to make the same decisions as before, even if the settings have changed.

**An order belongs to the browser that created it.** The browser gets a random secret in an `HttpOnly` cookie, and the order's ID is a hash of that secret. Any server can check a request without a lookup or a shared key, and an ID seen in a log or on the page is not enough to open the order. The cookie is sent only for its own order (`Path`) and only from our own pages (`SameSite=Strict`). In addition, Go's `http.CrossOriginProtection` refuses changes that another site makes a browser send (CSRF), so no CSRF token is needed.

**Foreign text cannot run as code (XSS).** The web app shows text with `textContent`, never as HTML. As a second layer, a `Content-Security-Policy` header lets the browser run and load only files from our own server, and keeps other sites from framing the page.

**The page's address names the flight, not the order.** It holds the ID of one departure, since a flight number such as LY315 flies on many days. A link can be shared, and whoever opens it gets an order of their own on the same flight. The order ID is kept in the browser's history entry (`history.state`), so reload, Back and Forward return to the order. Two tabs of one browser can still share an order, for example after duplicating a tab. The workflow then handles their changes one at a time, and both tabs show the result. If both change seats within the same second, the later selection wins, since each request carries the complete list.

**Logs tell the story of an order.** The worker logs each step with the order's workflow ID, and the server logs every change request. Expected errors, such as a taken seat, are not logged as failures. Payment codes are never logged.

**Errors say where they passed and with what arguments.** `errs.Wrapf` adds the function, file, line and arguments to the message, since Temporal does not carry stack traces between processes. It keeps the Temporal error type, because Temporal decides on retries by the outermost error. Customers get only the original message; the rest goes to the log.

**Where the spec was open:**

| Question | Choice |
|---|---|
| "3 retry attempts" | 3 attempts in total, retried automatically with the same code |
| Reply to a new order | Sent once Temporal has recorded it, without waiting for a worker |
| A worker crashes | Another takes over its orders after 1 second (`worker.sticky_timeout`), not Temporal's default 5 |
| Malformed code | Rejected at once, without using an attempt |
| Some requested seats are taken | All or nothing; the customer keeps the previous seats |
| What restarts the timer | A successful change, not a failed one or the same seats again |
| Do bags restart the timer? | No, only seats do |
| How many bags | A limit per seat for each kind; giving up seats removes the bags above it |
| Request arrives after the deadline, but before Temporal fires the timer | Refused: the deadline counts |
| A worker is stopped during a payment | It first finishes the check it has begun, so no attempt is lost |
| Timer runs out during payment | Payment finishes first, so nobody pays for lost seats |
| Seats cannot be confirmed after charging | Refund, and the order fails |

## Limitations

- Each seat change restarts the timer, as the spec asks, so a customer can hold seats indefinitely.
- Nothing limits how many seats one order can take, so one customer can hold a whole flight.
- An operator must cancel an order, not terminate it. Terminating stops the workflow before it can release its seats, and they stay held.
- Temporal accepts 2,000 updates to one workflow run. After that many changes, an order can no longer be changed or paid for, and it expires. Flights are not affected, since they continue as new.
- A flight's workflow never ends, not even after departure.
- There are no user accounts, so an order cannot be continued in another browser, nor after its cookie is deleted or 24 hours old.
- The cookie is marked `Secure` only when the server itself speaks HTTPS. Behind a proxy that handles HTTPS, this should be a setting.
- Payment codes are stored in Temporal's history as plain text. Real ones would need an encrypting data converter.
- The simulated provider shares the project's database. A real one would keep its own records, and take the order ID as the idempotency key.
- The server and the worker need the database to start, though not to keep running.
- Confirmations are written to the worker's log, not emailed.

## Possible improvements

These go beyond the spec, or against it, so they are left out:

- **A cap on the total hold time.** A seat change would still restart the 15 minutes, but never past, say, 45 minutes from the start of the order.
- **Another code after a failed payment.** The spec ends the order after 3 failures. The customer could instead get the rest of the hold time to enter a new code, with a limit on how often.
- **Holding seats later.** Today every click on a seat holds it, as the spec has the 15 minutes start when seats are chosen. Instead, clicks could stay in the browser until the customer presses "Continue", which holds all the chosen seats at once.
  - *For:* people who only look around block nobody, which is most of what "freeing seats early" below tries to solve, and with less machinery. There is also one request per order instead of one per click, so less load on a popular flight.
  - *Against:* customers learn later that a seat is gone, perhaps after choosing for a whole family, and the seat map shows fewer seats as taken than people are about to take. On a flight in high demand this means more disappointment at "Continue".
  - *When:* it suits flights with seats to spare. Holding at the click suits sales where seats go in seconds. The API needs no change, since it already takes the complete list of seats, all or nothing.
- **Freeing seats early when the customer leaves.** The page would send a signal as it closes (`pagehide` with `navigator.sendBeacon`), and the order would be marked "away". Its original deadline would stay as it is, beside a second one 3 minutes ahead, and the earlier of the two would count. Coming back would only remove the second, so a reload costs no time. The order ID is already in the browser's history entry, so Back and reload find the order; a closed tab would need it stored elsewhere, such as in `localStorage`. Browsers do not always send the signal, for example when a phone kills the page, so the 15 minutes would stay as the fallback. Each page load would have an ID of its own, and the order would be away only when none is left. That covers several tabs, and a reload whose "left" signal arrives after the new page has already opened.

## Tests

```bash
go test -race ./...                                          # unit tests only, no server needed
go test -race -tags IntegrationTests ./...                   # unit and integration tests
go test -race -tags IntegrationTests -run Integration ./...  # integration tests only
go test -race -tags e2eTest ./e2e                            # end-to-end tests only, opens a headless Chrome
golangci-lint run                                            # linters, set up in .golangci.yml
```

- **Rules:** plain Go tests, including thousands of random seat operations.
- **Workflows:** Temporal's test environment, where 15 minutes pass instantly.
- **Integration:** behind the `IntegrationTests` build tag, against real Temporal dev servers on free ports and PostgreSQL in Docker. These need the Temporal CLI and Docker, and fail without them.
  - `internal/catalog/postgres`: setup by several servers at once, price changes, refused mistakes, an outage.
  - `internal/payment/postgres`: one charge per order across restarts and several workers, refunds, an outage.
  - `internal/inventory`: races for a seat, worker restarts, repeated requests, replay, and continue-as-new under load.
  - `internal/booking`: lost replies, a worker dying during payment, refunds, cancellation. The stress tests add crowds, workers that come and go, and payments around the deadline.
  - `internal/api`: the backend over HTTP, including a real 10-second payment timeout.
- **End to end:** in `e2e`, behind a build tag of their own, `e2eTest`, so Chrome runs only when asked for. They build and run the real server and worker, and also need Chrome.
  - Database: a flight added and a price changed while customers book, a database that goes away, and a worker killed between charging and reporting it.
  - Browser: booking, two customers at once, being beaten to a seat, expiry, failed payment, reload and back, leaving while a change is under way, two tabs, a shared link, a stranger with the order's ID, injected code, keyboard, phone, a lost server.
  - API: bad and hostile requests, and 250 customers at once. After each rush, no seat may be sold twice or stay held.
  - Operations: killed processes, a Temporal outage, a distant Temporal, a request that never finishes, wrong settings, and shutdown, also during a payment.

For coverage of the running programs, set `E2E_COVERDIR` to an existing folder and read it with `go tool covdata percent -i=<folder>`.

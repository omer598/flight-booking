package order

import (
	"errors"
	"maps"
	"slices"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"flight-booking/internal/errs"
	"flight-booking/internal/inventory"
	"flight-booking/internal/payment"
)

// Workflow runs one order from creation to its end. Business failures such as
// an expired hold are normal results, reported in State and not as an error.
func Workflow(ctx workflow.Context, in Input) (State, error) {
	in = in.withDefaults()

	o := &order{
		in:       in,
		lock:     workflow.NewMutex(ctx),
		deadline: workflow.Now(ctx).Add(in.HoldDuration),
		state:    NewState(in),
	}
	if err := o.registerHandlers(ctx); err != nil {
		return State{}, errs.Wrapf(err, "input=%+v", in)
	}
	// The workflow logger adds the order's workflow ID, and stays quiet when
	// history is replayed.
	logger := workflow.GetLogger(ctx)
	logger.Info("order created", "flight", in.FlightID, "hold", in.HoldDuration)

	// Cancelling the workflow ends the wait below, but must not interrupt the
	// clean-up that follows it.
	work, _ := workflow.NewDisconnectedContext(ctx)

	o.waitWhileOpen(ctx, work)

	if o.state.Status == StatusPaying {
		o.pay(work)
	}

	// A handler still running would be cut off by returning.
	if err := workflow.Await(work, func() bool { return workflow.AllHandlersFinished(work) }); err != nil {
		return State{}, errs.Wrapf(err, "input=%+v", in)
	}

	logger.Info("order ended", "status", o.state.Status, "seats", o.state.Seats, "bags", o.state.Bags,
		"cents", o.state.TotalCents, "paymentAttempts", o.state.PaymentAttempt)

	return o.state, nil
}

// order is the state of one running workflow.
type order struct {
	in       Input
	state    State
	deadline time.Time

	paymentCode string // kept out of State, which customers can read

	// lock keeps steps that talk to the flight from interleaving: a seat
	// change, the start of a payment, and expiry.
	lock workflow.Mutex
}

func (this *order) registerHandlers(ctx workflow.Context) error {
	currentState := func() (State, error) {
		return this.state, nil
	}
	if err := workflow.SetQueryHandler(ctx, QueryState, currentState); err != nil {
		return errs.Wrapf(err, "query=%s", QueryState)
	}

	checkSeats := func(seats []string) error {
		err := this.checkOpen()

		return errs.Wrapf(err, "order=%s seats=%v", this.in.OrderID, seats)
	}
	seatOptions := workflow.UpdateHandlerOptions{Validator: checkSeats}

	if err := workflow.SetUpdateHandlerWithOptions(ctx, UpdateSelectSeats, this.selectSeats, seatOptions); err != nil {
		return errs.Wrapf(err, "update=%s", UpdateSelectSeats)
	}

	checkBags := func(bags map[string]int) error {
		err := this.checkOpen()

		return errs.Wrapf(err, "order=%s bags=%v", this.in.OrderID, bags)
	}
	bagOptions := workflow.UpdateHandlerOptions{Validator: checkBags}

	if err := workflow.SetUpdateHandlerWithOptions(ctx, UpdateSelectBags, this.selectBags, bagOptions); err != nil {
		return errs.Wrapf(err, "update=%s", UpdateSelectBags)
	}

	// A change in progress may still give the order seats, so only the handler,
	// which waits for it, can tell whether there are any.
	checkCode := func(code string) error {
		err := this.checkOpen()
		if !payment.ValidCode(code) {
			err = newError(ErrTypeInvalidCode, payment.ErrInvalidCode.Error())
		}

		return errs.Wrapf(err, "order=%s", this.in.OrderID)
	}
	payOptions := workflow.UpdateHandlerOptions{Validator: checkCode}

	err := workflow.SetUpdateHandlerWithOptions(ctx, UpdatePay, this.startPayment, payOptions)

	return errs.Wrapf(err, "update=%s", UpdatePay)
}

// waitWhileOpen returns once the order can no longer be changed. ctx is the
// cancellable workflow context; work is the one to clean up with.
func (this *order) waitWhileOpen(ctx, work workflow.Context) {
	for this.state.Status.Open() {
		deadline := this.deadline

		timeLeft := deadline.Sub(workflow.Now(ctx))
		orderChanged := func() bool {
			return !this.deadline.Equal(deadline) || !this.state.Status.Open()
		}

		changed, err := workflow.AwaitWithTimeout(ctx, timeLeft, orderChanged)
		if changed {
			continue
		}

		// A change may be in progress. Let it finish: if it succeeds, there is
		// a new deadline and the order lives on.
		_ = this.lock.Lock(work)

		switch {
		case !this.state.Status.Open():
		case err != nil:
			this.close(work, StatusCancelled, "The order was cancelled.")
		case this.deadline.Equal(deadline):
			message := "Time ran out, so your seats were released. You were not charged."
			if len(this.state.Seats) == 0 {
				message = "Time ran out before you chose seats. You were not charged."
			}

			this.close(work, StatusExpired, message)
		}

		this.lock.Unlock()
	}
}

// selectSeats makes seats the order's complete selection. A successful change
// restarts the timer; an empty selection gives all seats back.
func (this *order) selectSeats(ctx workflow.Context, seats []string) (State, error) {
	// Once a request is sent to the flight we must learn its result, even if
	// the workflow is cancelled in the meantime.
	ctx, _ = workflow.NewDisconnectedContext(ctx)
	arrived := workflow.Now(ctx)
	_ = this.lock.Lock(ctx)
	defer this.lock.Unlock()

	if err := this.checkOpenAt(arrived); err != nil {
		return State{}, errs.Wrapf(err, "order=%s seats=%v", this.in.OrderID, seats)
	}

	if sameSeats(this.state.Seats, seats) {
		return this.state, nil
	}

	for _, seat := range seats {
		if _, ok := this.in.Fares.SeatPrice(seat); !ok {
			unknownSeat := newError(inventory.ErrTypeInvalidRequest, "unknown seat "+seat)

			return State{}, errs.Wrapf(unknownSeat, "order=%s seats=%v", this.in.OrderID, seats)
		}
	}

	if len(seats) == 0 {
		if err := this.releaseSeats(ctx); err != nil {
			return State{}, errs.Wrapf(err, "order=%s seats=%v", this.in.OrderID, seats)
		}

		this.state.Status = StatusCreated
		this.state.Message = "Choose your seats."
	} else {
		err := workflow.ExecuteActivity(untilAnswered(ctx), activities.HoldSeats,
			this.in.FlightID, this.in.OrderID, seats).Get(ctx, nil)
		if err != nil {
			return State{}, errs.Wrapf(applicationError(err), "order=%s seats=%v", this.in.OrderID, seats)
		}

		this.state.Status = StatusHeld
		this.state.Message = "Your seats are held. Pay before the timer runs out."
	}

	this.state.Seats = append([]string{}, seats...)

	bags := this.in.Fares.TrimBags(this.state.Bags, len(seats))
	if len(seats) > 0 && !maps.Equal(bags, this.state.Bags) {
		this.state.Message += " You have fewer seats, so some bags were removed."
	}

	this.setBags(bags)
	this.deadline = workflow.Now(ctx).Add(this.in.HoldDuration)

	this.state.ExpiresAt = nil
	if this.state.Status == StatusHeld {
		expiresAt := this.deadline
		this.state.ExpiresAt = &expiresAt
	}

	workflow.GetLogger(ctx).Info("seats selected", "seats", this.state.Seats, "expiresAt", this.deadline)

	return this.state, nil
}

// selectBags makes bags the order's complete baggage. The timer keeps running:
// only a change of seats restarts it.
func (this *order) selectBags(ctx workflow.Context, bags map[string]int) (State, error) {
	// A seat change may be in progress, and decides how many bags are allowed.
	ctx, _ = workflow.NewDisconnectedContext(ctx)
	arrived := workflow.Now(ctx)
	_ = this.lock.Lock(ctx)
	defer this.lock.Unlock()

	if err := this.checkBags(bags, arrived); err != nil {
		return State{}, errs.Wrapf(err, "order=%s bags=%v", this.in.OrderID, bags)
	}

	withoutZeros := this.in.Fares.TrimBags(bags, len(this.state.Seats))
	this.setBags(withoutZeros)
	workflow.GetLogger(ctx).Info("bags selected", "bags", this.state.Bags, "cents", this.state.TotalCents)

	return this.state, nil
}

func (this *order) checkBags(bags map[string]int, arrived time.Time) error {
	if err := this.checkOpenAt(arrived); err != nil {
		return err
	}

	if this.state.Status == StatusCreated {
		return newError(ErrTypeNoSeats, "choose seats before adding bags")
	}

	if err := this.in.Fares.CheckBags(bags, len(this.state.Seats)); err != nil {
		return newError(inventory.ErrTypeInvalidRequest, err.Error())
	}

	return nil
}

func (this *order) setBags(bags map[string]int) {
	this.state.Bags = bags
	this.state.TotalCents = this.in.Fares.Total(this.state.Seats, bags)
}

// close ends the order without a sale. Callers hold the lock.
func (this *order) close(ctx workflow.Context, status Status, message string) {
	if len(this.state.Seats) > 0 {
		if err := this.releaseSeats(ctx); err != nil {
			workflow.GetLogger(ctx).Error("could not release seats", "error", err)
		}
	}

	this.state.Status = status
	this.state.Message = message
	this.state.Seats = []string{}
	this.setBags(map[string]int{})
	this.state.ExpiresAt = nil
}

func (this *order) releaseSeats(ctx workflow.Context) error {
	err := workflow.ExecuteActivity(untilAnswered(ctx), activities.ReleaseSeats,
		this.in.FlightID, this.in.OrderID).Get(ctx, nil)

	return errs.Wrapf(applicationError(err), "flight=%s order=%s", this.in.FlightID, this.in.OrderID)
}

// checkOpenAt also refuses what arrived after the deadline. The timer that ends
// the order may fire late, for example when all workers were down.
func (this *order) checkOpenAt(arrived time.Time) error {
	if err := this.checkOpen(); err != nil {
		return err
	}

	if !arrived.Before(this.deadline) {
		return newError(ErrTypeOrderClosed, "time ran out, so the order can no longer be changed")
	}

	return nil
}

func (this *order) checkOpen() error {
	if this.state.Status == StatusPaying {
		return newError(ErrTypePaymentInProgress, "a payment is already in progress")
	}

	if !this.state.Status.Open() {
		return newError(ErrTypeOrderClosed, "the order can no longer be changed: "+string(this.state.Status))
	}

	return nil
}

// activities is only used to name activities; the worker holds the real one.
var activities *Activities

// untilAnswered retries a request to the flight until it gets a definite
// answer. Giving up earlier could leave seats held that nobody would release.
func untilAnswered(ctx workflow.Context) workflow.Context {
	options := workflow.ActivityOptions{
		StartToCloseTimeout: 10 * time.Second,
		RetryPolicy:         &temporal.RetryPolicy{InitialInterval: time.Second, MaximumInterval: 30 * time.Second},
	}
	reliable := workflow.WithActivityOptions(ctx, options)

	return reliable
}

// applicationError unwraps the error an activity returned, so that callers of
// the order do not see how Temporal ran it.
func applicationError(err error) error {
	if appErr, ok := errors.AsType[*temporal.ApplicationError](err); ok {
		return appErr
	}

	return err
}

func sameSeats(a, b []string) bool {
	sortedA := slices.Sorted(slices.Values(a))
	sortedB := slices.Sorted(slices.Values(b))

	return slices.Equal(sortedA, sortedB)
}

package web

import (
	"context"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// defaultDeposit: vehicle's deposit_cents, else settings.rental.depositDefaultCents, else $200.
func defaultDeposit(ctx context.Context, q rowQuerier, cid uuid.UUID, vid string) int {
	deposit := 0
	_ = q.QueryRow(ctx, `SELECT deposit_cents FROM vehicles WHERE id=$1`, vid).Scan(&deposit)
	if deposit > 0 {
		return deposit
	}
	var raw []byte
	if err := q.QueryRow(ctx,
		`SELECT value FROM settings WHERE company_id=$1 AND key='rental'`, cid).Scan(&raw); err == nil {
		m := map[string]any{}
		if jsonUnmarshal(raw, &m) == nil {
			if v, ok := m["depositDefaultCents"].(float64); ok && int(v) > 0 {
				return int(v)
			}
		}
	}
	return 20000
}

type newResVehicle struct {
	ID             uuid.UUID
	Label          string
	Plate          string
	Status         string
	DailyRateCents int
}

type newResCustomer struct {
	ID    uuid.UUID
	Name  string
	Email string
}

type newResInsurance struct {
	Code             string
	Name             string
	PricePerDayCents int
}

func (h *Handler) renderReservationNew(w http.ResponseWriter, r *http.Request, cid uuid.UUID, form map[string]string, errMsg string) {
	ctx := r.Context()
	vehicles := []newResVehicle{}
	if rows, err := h.Pool.Query(ctx, `
		SELECT id, TRIM(COALESCE(year::text,'')||' '||COALESCE(make,'')||' '||COALESCE(model,'')),
		       COALESCE(license_plate,''), status, daily_rate_cents
		FROM vehicles WHERE company_id=$1 AND status <> 'inactive'
		ORDER BY make, model, year`, cid); err == nil {
		for rows.Next() {
			var v newResVehicle
			if rows.Scan(&v.ID, &v.Label, &v.Plate, &v.Status, &v.DailyRateCents) == nil {
				vehicles = append(vehicles, v)
			}
		}
		rows.Close()
	}
	customers := []newResCustomer{}
	if rows, err := h.Pool.Query(ctx, `
		SELECT id, first_name||' '||last_name, COALESCE(email,'')
		FROM customers WHERE company_id=$1
		ORDER BY first_name, last_name LIMIT 2000`, cid); err == nil {
		for rows.Next() {
			var c newResCustomer
			if rows.Scan(&c.ID, &c.Name, &c.Email) == nil {
				customers = append(customers, c)
			}
		}
		rows.Close()
	}
	insurance := []newResInsurance{}
	if rows, err := h.Pool.Query(ctx, `
		SELECT code, name, price_per_day_cents FROM insurance_catalog
		WHERE company_id=$1 AND is_active ORDER BY price_per_day_cents`, cid); err == nil {
		for rows.Next() {
			var i newResInsurance
			if rows.Scan(&i.Code, &i.Name, &i.PricePerDayCents) == nil {
				insurance = append(insurance, i)
			}
		}
		rows.Close()
	}
	if form == nil {
		now := time.Now().Truncate(time.Hour).Add(time.Hour)
		form = map[string]string{
			"from":      now.Format("2006-01-02T15:04"),
			"to":        now.AddDate(0, 0, 1).Format("2006-01-02T15:04"),
			"custMode":  "existing",
			"status":    "confirmed",
			"source":    "manager",
			"sendEmail": "1",
		}
		if v := r.URL.Query().Get("vehicle"); v != "" {
			form["vehicleId"] = v
		}
		if c := r.URL.Query().Get("customer"); c != "" {
			form["customerId"] = c
		}
	}
	h.render(w, r, "admin/reservation_new.html", "New reservation", "reservations", map[string]any{
		"Vehicles": vehicles, "Customers": customers, "Insurance": insurance,
		"F": form, "Err": errMsg,
	})
}

func (h *Handler) ReservationNewGet(w http.ResponseWriter, r *http.Request) {
	s, _ := From(r)
	h.renderReservationNew(w, r, *s.CompanyID, nil, "")
}

func (h *Handler) ReservationNewPost(w http.ResponseWriter, r *http.Request) {
	s, _ := From(r)
	cid := *s.CompanyID
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", 400)
		return
	}
	form := map[string]string{}
	for _, k := range []string{"vehicleId", "from", "to", "custMode", "customerId",
		"firstName", "lastName", "email", "phone", "licenseNumber",
		"insurance", "deposit", "status", "source", "notes", "sendEmail"} {
		form[k] = strings.TrimSpace(r.FormValue(k))
	}
	fail := func(msg string) { h.renderReservationNew(w, r, cid, form, msg) }

	vid := form["vehicleId"]
	if _, err := uuid.Parse(vid); err != nil {
		fail("Pick a vehicle.")
		return
	}
	from, err1 := parseLocal(form["from"])
	to, err2 := parseLocal(form["to"])
	if err1 != nil || err2 != nil {
		fail("Enter valid pick-up and return dates.")
		return
	}
	if !to.After(from) {
		fail("Return must be after pick-up.")
		return
	}
	status := form["status"]
	if status != "pending" && status != "confirmed" {
		status = "confirmed"
	}
	source := form["source"]
	if source != "manager" && source != "walkin" {
		source = "manager"
	}

	ctx := r.Context()
	tx, err := h.Pool.Begin(ctx)
	if err != nil {
		fail("Database error: " + err.Error())
		return
	}
	defer tx.Rollback(ctx)

	var vehLabel string
	if err := tx.QueryRow(ctx, `
		SELECT TRIM(COALESCE(year::text,'')||' '||COALESCE(make,'')||' '||COALESCE(model,''))
		FROM vehicles WHERE id=$1 AND company_id=$2`, vid, cid).Scan(&vehLabel); err != nil {
		fail("That vehicle was not found.")
		return
	}

	var custID uuid.UUID
	var custFirst, custLast, custEmail string
	if form["custMode"] == "new" {
		custFirst, custLast = form["firstName"], form["lastName"]
		custEmail = strings.ToLower(form["email"])
		if custFirst == "" || custLast == "" {
			fail("Enter the new customer's first and last name.")
			return
		}
		if custEmail != "" {
			_ = tx.QueryRow(ctx, `SELECT id FROM customers WHERE company_id=$1 AND LOWER(email)=$2 LIMIT 1`,
				cid, custEmail).Scan(&custID)
		}
		if custID == uuid.Nil {
			if err := tx.QueryRow(ctx, `
				INSERT INTO customers (company_id, first_name, last_name, email, phone, license_number)
				VALUES ($1,$2,$3,NULLIF($4,''),NULLIF($5,''),NULLIF($6,'')) RETURNING id`,
				cid, custFirst, custLast, custEmail, form["phone"], strings.ToUpper(form["licenseNumber"])).Scan(&custID); err != nil {
				fail("Could not create customer: " + err.Error())
				return
			}
		}
	} else {
		if err := tx.QueryRow(ctx, `
			SELECT id, first_name, last_name, COALESCE(email,'') FROM customers
			WHERE id=$1 AND company_id=$2`, form["customerId"], cid).Scan(&custID, &custFirst, &custLast, &custEmail); err != nil {
			fail("Pick a customer, or switch to New customer.")
			return
		}
	}

	pricing, err := h.priceFor(ctx, cid, uuid.MustParse(vid), from, to)
	if err != nil {
		fail("Pricing error: " + err.Error())
		return
	}

	insuranceCode, insuranceLabel, insuranceTotal := form["insurance"], "", 0
	if insuranceCode != "" && insuranceCode != "none" {
		var perDay int
		if err := tx.QueryRow(ctx,
			`SELECT name, price_per_day_cents FROM insurance_catalog WHERE company_id=$1 AND code=$2 AND is_active`,
			cid, insuranceCode).Scan(&insuranceLabel, &perDay); err == nil {
			insuranceTotal = perDay * pricing.Days
		} else {
			insuranceCode = ""
		}
	} else {
		insuranceCode = ""
	}
	total := pricing.TotalCents + insuranceTotal

	deposit := 0
	if d := form["deposit"]; d != "" {
		f, err := strconv.ParseFloat(d, 64)
		if err != nil || f < 0 {
			fail("Deposit must be a dollar amount, e.g. 200 or 200.00.")
			return
		}
		deposit = int(f*100 + 0.5)
	} else {
		deposit = defaultDeposit(ctx, tx, cid, vid)
	}

	var resID uuid.UUID
	var bookingNumber string
	err = tx.QueryRow(ctx, `
		INSERT INTO reservations (company_id, customer_id, vehicle_id, pickup_at, return_at, status,
		  daily_rate_cents, rental_days, subtotal_cents, tax_cents, total_cents,
		  insurance_code, insurance_total_cents, security_deposit_cents, notes, source)
		VALUES ($1,$2,$3::uuid,$4,$5,$6,$7,$8,$9,$10,$11,NULLIF($12,''),$13,$14,NULLIF($15,''),$16)
		RETURNING id, booking_number`,
		cid, custID, vid, from, to, status, pricing.DailyRateCents, pricing.Days,
		pricing.SubtotalCents, pricing.TaxCents, total,
		insuranceCode, insuranceTotal, deposit, form["notes"], source).Scan(&resID, &bookingNumber)
	if err != nil {
		if strings.Contains(err.Error(), "no_overlap") {
			fail("That vehicle is already booked for some of those dates. Pick other dates or another vehicle.")
			return
		}
		fail("Could not create reservation: " + err.Error())
		return
	}
	if err := tx.Commit(ctx); err != nil {
		fail("Could not save reservation: " + err.Error())
		return
	}

	if _, err := h.EnsurePreInvoice(ctx, cid, resID); err != nil {
		log.Printf("pre-invoice: %v", err)
	}
	if form["sendEmail"] == "1" && custEmail != "" {
		go h.sendBookingConfirmation(context.Background(), cid, BookingConfirmPayload{
			ResID:          resID,
			BookingNumber:  bookingNumber,
			ToEmail:        custEmail,
			CustomerName:   custFirst + " " + custLast,
			CustomerFirst:  custFirst,
			CustomerID:     custID,
			VehicleLabel:   vehLabel,
			PickupAt:       from.Format("Mon 02 Jan 2006 · 15:04"),
			ReturnAt:       to.Format("Mon 02 Jan 2006 · 15:04"),
			Days:           pricing.Days,
			DailyRateCents: pricing.DailyRateCents,
			SubtotalCents:  pricing.SubtotalCents,
			InsuranceLabel: insuranceLabel,
			InsuranceCents: insuranceTotal,
			TaxLabel:       pricing.TaxLabel,
			TaxRatePct:     pricing.TaxRatePct,
			TaxCents:       pricing.TaxCents,
			TotalCents:     total,
			DepositCents:   deposit,
		})
	}
	http.Redirect(w, r, "/admin/reservations/"+resID.String()+"?flash=Reservation+"+bookingNumber+"+created", http.StatusSeeOther)
}

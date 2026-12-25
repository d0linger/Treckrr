// Live rate/cost preview for the booking form. Mirrors internal/calc.
(function () {
	"use strict";

	var form = document.querySelector("[data-entry-form]");
	if (!form) return;
	var unified = form.treckrrBooking || null;

	var amount = window.TreckrrMoney.amount;
	var fmt = function (n) {
		return n.toLocaleString("de-DE", { minimumFractionDigits: 2, maximumFractionDigits: 2 }) + " €";
	};

	var pricing = null;
	var byId = function (list, id) {
		for (var i = 0; i < list.length; i++) { if (list[i].id === id) return list[i]; }
		return null;
	};

	var panels = {
		gespann: form.querySelector('[data-mode-panel="gespann"]'),
		manual: form.querySelector('[data-mode-panel="manual"]')
	};
	var rateEl = form.querySelector("[data-rate]");
	var costEl = form.querySelector("[data-cost]");
	var hoursEl = form.querySelector("[data-hours]");
	var unitEl = form.querySelector("[data-unit]");
	var hOnly = form.querySelector("[data-h-only]");
	var qtyOnly = form.querySelector("[data-qty-only]");
	var qtyEl = form.querySelector("[data-qty]");
	var unitPriceEl = form.querySelector("[data-unit-price]");
	var qtyCostEl = form.querySelector("[data-qty-cost]");
	var unitLabels = form.querySelectorAll("[data-unit-label]");
	var unitCustomWrap = form.querySelector("[data-unit-custom]");
	var unitCustomInput = form.querySelector("[data-unit-custom-input]");
	var noTractorNote = form.querySelector("[data-no-tractor-note]");

	// Mirrors models.PriceBase.BilledHours: catalog machine hours up to the basis'
	// minimum are billed at the minimum, longer ones round up to its increment.
	// Whole thousandths of an hour keep 1,1 / 0,1 from drifting past 11 steps in
	// floating point.
	var billingIncrement = Math.round((parseFloat(form.dataset.billingIncrement) || 0) * 1000);
	var billingMinimum = Math.round((parseFloat(form.dataset.billingMinimum) || 0) * 1000);
	function billedHours(hours) {
		if (!(hours > 0) || (billingIncrement <= 0 && billingMinimum <= 0)) return hours;
		var milli = Math.round(hours * 1000);
		if (billingMinimum >= billingIncrement && milli <= billingMinimum) return billingMinimum / 1000;
		if (billingIncrement > 0) milli = Math.ceil(milli / billingIncrement) * billingIncrement;
		return milli / 1000;
	}

	// Mirrors applyPriceTerm: the neighbor's standing term effective on the
	// booking date discounts own catalog machine rates, never incoming work.
	var priceTerms = [];
	try { priceTerms = JSON.parse(form.dataset.priceTerms || "[]"); } catch (_) { priceTerms = []; }
	// Is this work of the neighbor? A stored booking has its fixed direction in a
	// hidden field.
	function incoming() {
		var direction = form.querySelector('[name="booking_direction"]:checked, [name="booking_direction"][type="hidden"]');
		return !!direction && direction.value !== "out";
	}
	function effectivePriceTerm() {
		if (incoming()) return null;
		var date = (form.querySelector('[name="entry_date"]') || {}).value || "";
		var selected = null;
		priceTerms.forEach(function (term) {
			if (term.from <= date && (!term.to || date <= term.to) && (!selected || term.from > selected.from)) selected = term;
		});
		return selected;
	}

	function decVal(el) { return parseFloat((((el && el.value) || "0")).replace(",", ".")) || 0; }
	function isHours() {
		var u = ((unitEl && unitEl.value) || "").trim();
		return u === "" || u === "h";
	}
	// The effective unit label (resolves the "Andere Einheit" option to its text).
	function unitValue() {
		var v = ((unitEl && unitEl.value) || "").trim();
		if (v === "__custom") return ((unitCustomInput && unitCustomInput.value) || "").trim();
		return v;
	}

	function currentMode() {
		var select = form.querySelector('select[name="mode"]');
		if (select) return select.value || "gespann";
		var checked = form.querySelector("[data-mode-toggle]:checked");
		return checked ? checked.value : "gespann";
	}

	// One visible choice drives the original successful controls. Keeping their
	// names and change events intact preserves capture, offline and POST contracts.
	var billingSelect = null;
	if (!unified && unitEl && unitEl.tagName === "SELECT" && form.querySelector("[data-mode-toggle]")) {
		var unitField = unitEl.closest(".field");
		var modeGroup = form.querySelector("[data-mode-toggle]").closest(".segmented");
		if (unitField && modeGroup) {
			var billingField = document.createElement("label");
			billingField.className = "field";
			var billingLabel = document.createElement("span");
			billingLabel.textContent = "Abrechnung";
			billingSelect = document.createElement("select");
			billingSelect.className = "select";
			billingSelect.setAttribute("data-billing-select", "");
			billingSelect.add(new Option("Stunden · fixes Gespann", "h:gespann"));
			billingSelect.add(new Option("Stunden · freie Zusammenstellung", "h:manual"));
			Array.from(unitEl.options).forEach(function (option) {
				if (option.value !== "h") billingSelect.add(new Option(option.textContent, option.value));
			});
			billingField.append(billingLabel, billingSelect);
			unitField.before(billingField);
			unitField.hidden = true;
			modeGroup.hidden = true;
			billingSelect.addEventListener("change", function () {
				var parts = billingSelect.value.split(":");
				unitEl.value = parts[0];
				if (parts[1]) {
					var mode = form.querySelector('[data-mode-toggle][value="' + parts[1] + '"]');
					mode.checked = true;
					mode.dispatchEvent(new Event("change", { bubbles: true }));
				}
				unitEl.dispatchEvent(new Event("change", { bubbles: true }));
			});
		}
	}

	/** Reflects canonical billing controls and makes any additional person charge visible. */
	function syncBillingChoice() {
		if (unified) { unified.update(); return; }
		if (billingSelect) billingSelect.value = isHours() ? "h:" + currentMode() : unitEl.value;
		var person = form.querySelector('select[name="person_id"]');
		var summary = form.querySelector("[data-person-details] > summary .small");
		if (person && summary) summary.textContent = person.value ? person.selectedOptions[0].textContent : "optional";
	}

	function machineRates(ids) {
		if (!pricing) return 0;
		var sum = 0;
		ids.forEach(function (id) {
			var m = byId(pricing.machines, id);
			if (m) sum += m.rate;
		});
		return sum;
	}

	// Versions replace each other. ISO dates compare lexically, so the newest
	// effective version on the selected booking date can be chosen without
	// timezone conversion changing the calendar day.
	function effectiveAdjustment() {
		if (!pricing || !pricing.adjustments) return null;
		var date = (form.querySelector('[name="entry_date"]') || {}).value || "";
		var selected = null;
		pricing.adjustments.forEach(function (candidate) {
			if (candidate.effective_from <= date && (!selected || candidate.effective_from > selected.effective_from)) selected = candidate;
		});
		return selected;
	}

	// Returns { ps, loadCost, machineIds, hasTractor } or null when the selection
	// cannot be priced. A rig without a tractor is priceable as long as it carries
	// a machine — the customer's own tractor pulls it — and mirrors the same
	// all-or-nothing rule the server applies in calc.GespannRate: half a tractor
	// pair has no rate, so it stays unpriced here too.
	function resolveSelection() {
		if (!pricing) return null;
		var ids = [];
		if (currentMode() === "gespann") {
			var gid = parseInt(form.querySelector("[data-gespann-select]").value, 10);
			if (!gid) return null;
			var g = byId(pricing.gespanne, gid);
			if (!g) return null;
			ids = g.machines || [];
			if (!g.tractor && !g.load) {
				if (!ids.length) return null;
				return { ps: 0, loadCost: 0, machineIds: ids, hasTractor: false };
			}
			if (!g.tractor || !g.load) return null;
			var t = byId(pricing.tractors, g.tractor);
			var l = byId(pricing.loads, g.load);
			if (!t || !l) return null;
			return { ps: t.ps, loadCost: l.cost, machineIds: ids, hasTractor: true, tractorName: t.name, loadName: l.name };
		}
		form.querySelectorAll("[data-machine]:checked").forEach(function (c) {
			ids.push(parseInt(c.value, 10));
		});
		var tid = parseInt(form.querySelector("[data-tractor-select]").value, 10);
		var lid = parseInt(form.querySelector("[data-load-select]").value, 10);
		if (!tid && !lid) {
			if (!ids.length) return null;
			return { ps: 0, loadCost: 0, machineIds: ids, hasTractor: false };
		}
		if (!tid || !lid) return null;
		var tr = byId(pricing.tractors, tid);
		var lo = byId(pricing.loads, lid);
		if (!tr || !lo) return null;
		return { ps: tr.ps, loadCost: lo.cost, machineIds: ids, hasTractor: true, tractorName: tr.name, loadName: lo.name };
	}

	// The hourly rate of a priced selection on the booking date: tractor share,
	// machine shares, the fuel adjustment in force and a price agreement, in the
	// same order and rounding as before.
	function rateFor(sel, adjustment, term) {
		var rate = amount(1, amount(sel.ps, sel.loadCost) + machineRates(sel.machineIds) + (adjustment ? adjustment.amount : 0));
		return term ? amount(rate, 1 - term.pct / 100) : rate;
	}

	// Rate plate ("Typenschild"): shows which parts make up the hourly rate. The
	// figures are the ones the rate is computed from; nothing is recalculated here.
	var linesEl = form.querySelector("[data-rate-lines]");
	var titleEl = form.querySelector("[data-rate-title]");
	var linesHint = linesEl && linesEl.firstElementChild ? linesEl.firstElementChild.cloneNode(true) : null;
	var plain = function (n) { return n.toLocaleString("de-DE", { maximumFractionDigits: 4 }); };
	function plateRow(what, how, value) {
		var row = document.createElement("div"); row.className = "plate__row";
		var name = document.createElement("span"); name.className = "plate__what"; name.textContent = what;
		var val = document.createElement("span"); val.className = "plate__val"; val.textContent = value;
		row.append(name, val);
		if (how) { var hint = document.createElement("span"); hint.className = "plate__how"; hint.textContent = how; row.appendChild(hint); }
		return row;
	}
	function renderLines(sel, adjustment, term) {
		if (!linesEl) return;
		linesEl.replaceChildren();
		if (!sel) {
			if (linesHint) linesEl.appendChild(linesHint.cloneNode(true));
			if (titleEl) titleEl.textContent = "Berechnung";
			return;
		}
		if (sel.hasTractor) linesEl.appendChild(plateRow(sel.tractorName || "Traktor",
			plain(sel.ps) + " PS × " + fmt(sel.loadCost) + (sel.loadName ? " (" + sel.loadName + ")" : ""), fmt(amount(sel.ps, sel.loadCost)) + "/h"));
		sel.machineIds.forEach(function (id) {
			var m = byId(pricing.machines, id);
			if (m) linesEl.appendChild(plateRow(m.name || "Maschine", m.width ? plain(m.width) + " AB × " + fmt(m.cost_per_ab) : "", fmt(m.rate) + "/h"));
		});
		if (adjustment && adjustment.amount) linesEl.appendChild(plateRow(adjustment.label || "Zuschlag", "je Stunde", fmt(adjustment.amount) + "/h"));
		if (term) linesEl.appendChild(plateRow(term.label || "Preisvereinbarung", "Preisvereinbarung", "−" + plain(term.pct) + " %"));
		if (titleEl) {
			var chosen = gespannSelect && currentMode() === "gespann" ? gespannSelect.options[gespannSelect.selectedIndex] : null;
			titleEl.textContent = chosen && chosen.value ? chosen.textContent : "Freie Zusammenstellung";
		}
	}

	// Gespann tiles: the catalogue's rigs as large targets with their rate. The
	// select stays the form control (favourites, drafts and offline replay use
	// it); a tile only sets its value. When every rig fits on a tile the select
	// leaves the visual flow, otherwise it remains as the full list.
	var TILE_MAX = 8;
	var gespannSelect = form.querySelector("[data-gespann-select]");
	var tilesEl = form.querySelector("[data-gespann-tiles]");
	function gespannSelection(gid) {
		var g = pricing && gid ? byId(pricing.gespanne, gid) : null;
		if (!g) return null;
		var ids = g.machines || [];
		if (!g.tractor && !g.load) return ids.length ? { ps: 0, loadCost: 0, machineIds: ids, hasTractor: false } : null;
		if (!g.tractor || !g.load) return null;
		var t = byId(pricing.tractors, g.tractor), l = byId(pricing.loads, g.load);
		return t && l ? { ps: t.ps, loadCost: l.cost, machineIds: ids, hasTractor: true } : null;
	}
	function renderTiles() {
		if (!tilesEl || !gespannSelect) return;
		var options = Array.prototype.filter.call(gespannSelect.options, function (o) { return o.value; });
		// A rebuild (pricing loaded, options changed) must not drop keyboard focus.
		var focused = tilesEl.contains(document.activeElement) ? document.activeElement.dataset.value : null;
		tilesEl.replaceChildren();
		options.slice(0, TILE_MAX).forEach(function (option) {
			var tile = document.createElement("button");
			tile.type = "button"; tile.className = "tile"; tile.setAttribute("role", "radio"); tile.dataset.value = option.value;
			var name = document.createElement("span"); name.className = "tile__name"; name.textContent = option.textContent;
			var rate = document.createElement("span"); rate.className = "tile__rate";
			tile.append(name, rate);
			tilesEl.appendChild(tile);
		});
		tilesEl.hidden = !options.length;
		var replaced = options.length > 0 && options.length <= TILE_MAX;
		gespannSelect.classList.toggle("seg-source", replaced);
		if (replaced) { gespannSelect.setAttribute("aria-hidden", "true"); gespannSelect.tabIndex = -1; }
		else { gespannSelect.removeAttribute("aria-hidden"); gespannSelect.removeAttribute("tabindex"); }
		syncTiles();
		if (focused !== null) {
			var again = tilesEl.querySelector('.tile[data-value="' + CSS.escape(focused) + '"]') || tilesEl.querySelector('.tile[tabindex="0"]');
			if (again && !tilesEl.hidden) again.focus();
		}
	}
	function syncTiles() {
		if (!tilesEl || !gespannSelect) return;
		var tiles = tilesEl.querySelectorAll(".tile"), adjustment = effectiveAdjustment(), term = effectivePriceTerm(), any = false;
		Array.prototype.forEach.call(tiles, function (tile) {
			var on = tile.dataset.value === gespannSelect.value;
			if (on) any = true;
			tile.setAttribute("aria-checked", on ? "true" : "false");
			tile.tabIndex = on ? 0 : -1;
			tile.disabled = gespannSelect.disabled;
			var sel = gespannSelection(parseInt(tile.dataset.value, 10));
			tile.lastElementChild.textContent = sel ? fmt(rateFor(sel, adjustment, term)) + "/h" : "";
		});
		if (!any && tiles.length) tiles[0].tabIndex = 0;
		// The select is hidden from assistive technology while the tiles stand in
		// for it, so the tiles carry its required state.
		if (gespannSelect.classList.contains("seg-source") && gespannSelect.required) tilesEl.setAttribute("aria-required", "true");
		else tilesEl.removeAttribute("aria-required");
	}
	function pickTile(tile) {
		if (!tile || gespannSelect.disabled) return;
		if (gespannSelect.value !== tile.dataset.value) {
			gespannSelect.value = tile.dataset.value;
			gespannSelect.dispatchEvent(new Event("input", { bubbles: true }));
			gespannSelect.dispatchEvent(new Event("change", { bubbles: true }));
		}
		syncTiles();
		tile.focus();
	}
	if (tilesEl && gespannSelect) {
		tilesEl.addEventListener("click", function (e) { pickTile(e.target.closest(".tile")); });
		tilesEl.addEventListener("keydown", function (e) {
			var tiles = Array.prototype.slice.call(tilesEl.querySelectorAll(".tile")), at = tiles.indexOf(document.activeElement);
			var step = e.key === "ArrowRight" || e.key === "ArrowDown" ? 1 : e.key === "ArrowLeft" || e.key === "ArrowUp" ? -1 : 0;
			if (at < 0 || !step) return;
			e.preventDefault();
			pickTile(tiles[(at + step + tiles.length) % tiles.length]);
		});
		// Favourites reorder the options; the tiles follow the select's order.
		new MutationObserver(renderTiles).observe(gespannSelect, { childList: true });
		gespannSelect.addEventListener("seg:sync", syncTiles);
		var gespannLabel = gespannSelect.closest("label");
		if (gespannLabel) gespannLabel.addEventListener("click", function (e) {
			if (!gespannSelect.classList.contains("seg-source") || tilesEl.contains(e.target) || e.target === gespannSelect) return;
			e.preventDefault();
			var first = tilesEl.querySelector('.tile[tabindex="0"]');
			if (first) first.focus();
		});
		renderTiles();
	}

	// Hour stepper: quarter-hour buttons next to the hours field. The field keeps
	// its own value and validation; the buttons only type into it.
	form.addEventListener("click", function (e) {
		var step = e.target.closest ? e.target.closest("[data-hours-step]") : null;
		if (!step || !hoursEl || hoursEl.disabled) return;
		var next = Math.max(0, Math.round((decVal(hoursEl) + parseFloat(step.getAttribute("data-hours-step"))) * 10000) / 10000);
		hoursEl.value = next ? String(next) : "";
		hoursEl.dispatchEvent(new Event("input", { bubbles: true }));
	});

	// Hour meter (Ausbaukarte II #30): once the operator opens the meter
	// section, the start reading is prefilled with the selected tractor's last
	// end reading, until it is typed over. Values only; no submit handler.
	var meterBox = form.querySelector("[data-meter]");
	var meterStart = form.querySelector("[data-meter-start]");
	var meterLast = {};
	try { meterLast = JSON.parse(form.dataset.meterLast || "{}"); } catch (_) { meterLast = {}; }
	function currentTractorId() {
		if (currentMode() === "gespann") {
			var gid = parseInt((form.querySelector("[data-gespann-select]") || {}).value, 10);
			var g = pricing && gid ? byId(pricing.gespanne, gid) : null;
			return g && g.tractor ? g.tractor : 0;
		}
		return parseInt((form.querySelector("[data-tractor-select]") || {}).value, 10) || 0;
	}
	function syncMeter() {
		if (!meterBox || !meterBox.open || !meterStart) return;
		var last = meterLast[String(currentTractorId())];
		if (last !== undefined && (meterStart.value === "" || meterStart.dataset.autofilled === "1")) {
			meterStart.value = last;
			meterStart.dataset.autofilled = "1";
		}
	}
	if (meterBox) meterBox.addEventListener("toggle", syncMeter);
	if (meterStart) meterStart.addEventListener("input", function () { meterStart.dataset.autofilled = ""; });

	function update() {
		syncMeter();
		syncTiles();
		if (unified && !unified.standard()) { unified.update(); return; }
		if (!isHours()) {
			var q = decVal(qtyEl), p = decVal(unitPriceEl);
			if (qtyCostEl) qtyCostEl.textContent = (q > 0 && p > 0) ? fmt(amount(q, p)) : "–";
			if (noTractorNote) noTractorNote.hidden = true;
			if (unified) unified.update();
			return;
		}
		var sel = resolveSelection();
		if (noTractorNote) noTractorNote.hidden = !(sel && sel.hasTractor === false);
		if (!sel) {
			if (unified) unified.update(null, null);
			rateEl.textContent = "–";
			costEl.textContent = "–";
			renderLines(null);
			return;
		}
		var adjustment = effectiveAdjustment();
		var term = effectivePriceTerm();
		var rate = rateFor(sel, adjustment, term);
		renderLines(sel, adjustment, term);
		rateEl.textContent = fmt(rate) + " / h";
		var hours = billedHours(parseFloat((hoursEl.value || "0").replace(",", ".")));
		var cost = hours > 0 ? amount(hours, rate) : null;
		costEl.textContent = cost === null ? "–" : fmt(cost);
		if (unified) unified.update(cost, rate, adjustment, hours > 0 ? hours : null, term);
	}

	function applyMode() {
		if (unified) { unified.refreshVisibility(); update(); return; }
		var mode = currentMode();
		if (panels.gespann) panels.gespann.hidden = mode !== "gespann";
		if (panels.manual) panels.manual.hidden = mode !== "manual";
		update();
	}

	// Toggle the hour path (rig + rate) vs the quantity path (menge × unit price)
	// based on the chosen unit; hidden fields are barred from HTML validation.
	function applyUnit() {
		if (unified) { unified.refreshVisibility(); update(); return; }
		if (unitCustomWrap) unitCustomWrap.hidden = !(unitEl && unitEl.value === "__custom");
		var hours = isHours();
		if (hOnly) hOnly.hidden = !hours;
		if (qtyOnly) qtyOnly.hidden = hours;
		// A hidden select still submits: a person picked on the hours path would
		// ride along into a quantity booking the user can no longer see it on.
		if (!hours) {
			var personSel = form.querySelector('select[name="person_id"]');
			if (personSel) personSel.value = "";
		}
		// The hours field is `required`, but on the quantity path it's inside the
		// display:none panel; a required non-focusable field makes Chromium abort the
		// submit silently ("invalid form control is not focusable"). Only require it
		// while it's the visible path so a quantity booking can actually be saved.
		if (hoursEl) hoursEl.required = hours;
		var label = unitValue() || "Einheit";
		for (var i = 0; i < unitLabels.length; i++) unitLabels[i].textContent = label;
		update();
	}

	form.addEventListener("input", function (e) {
		if (e.target.matches("[data-unit], [data-unit-custom-input]")) applyUnit();
		else update();
	});
	form.addEventListener("change", function (e) {
		if (e.target.matches("[data-mode-toggle], [data-mode-select]")) applyMode();
		else if (e.target.matches("[data-unit], [data-unit-custom-input]")) applyUnit();
		else update();
		syncBillingChoice();
	});
	form.addEventListener("reset", function () {
		setTimeout(function () { applyMode(); applyUnit(); syncBillingChoice(); }, 0);
	});
	window.addEventListener("pageshow", syncBillingChoice);
	syncBillingChoice();

	var previews = form.querySelectorAll("[data-rate-preview]");
	function setLoading(on) { for (var i = 0; i < previews.length; i++) previews[i].classList.toggle("is-loading", on); }
	setLoading(true);
	fetch(form.getAttribute("data-pricing-url"), { credentials: "same-origin" })
		.then(function (r) { if (!r.ok) throw new Error("pricing"); return r.json(); })
		.then(function (data) {
			pricing = {
				tractors: data.tractors || [],
				loads: data.loads || [],
				machines: data.machines || [],
				gespanne: data.gespanne || [],
				adjustments: data.adjustments || []
			};
			renderTiles();
			applyMode();
		})
		.catch(function () {
			var status = form.querySelector("[data-pricing-status]");
			if (status) { status.hidden = false; status.textContent = "Maschinenpreis-Vorschau nicht verfügbar. Beim Speichern wird der Preis aus der Grundlage berechnet."; }
		})
		.then(function () { setLoading(false); });

	// Pre-save guard: warn (never block) on implausible hours or a same-day
	// duplicate of the same task. Keeps the form intact — a cancelled confirm just
	// stays on the page. requestSubmit() re-fires this handler with the flag set.
	form.addEventListener("submit", function (e) {
		if (unified && !unified.standard()) return;
		if (form.dataset.checked === "1") return;              // re-submit after the precheck → let it through
		if (form.dataset.checking === "1") { e.preventDefault(); return; } // a precheck is already in flight
		var q = form.querySelector('[name="year_id"]'), n = form.querySelector('[name="neighbor_id"]');
		if (!n || !q) return; // no ids → no duplicate check
		e.preventDefault();
		form.dataset.checking = "1";
		var params = new URLSearchParams({
			neighbor_id: n.value, year_id: q.value,
			entry_date: (form.querySelector('[name="entry_date"]') || {}).value || "",
			// The server compares own bookings only, not work of the neighbor.
			task_label: (!incoming() && (form.querySelector('[name="task_label"]') || {}).value) || "",
			// On the quantity path the hidden hours field may still hold a stale value;
			// send "0" so the >24h plausibility check doesn't fire on a unit booking.
			hours: (isHours() && hoursEl && hoursEl.value) || "0"
		});
		// A booking that is being changed is no second one of itself.
		var stored = /^\/entries\/(\d+)\/update$/.exec(form.getAttribute("action") || "");
		if (stored) params.set("entry_id", stored[1]);
		function go() {
			form.dataset.checked = "1";
			// The first (prevented) submit already tripped app.js's double-submit
			// guard (dataset.submitting="1"); clear it so this programmatic re-submit
			// isn't mistaken for a duplicate click and blocked — which would leave the
			// button spinning forever and never POST the booking.
			form.dataset.submitting = "";
			form.requestSubmit();
		}
		// Bounded: on a weak connection the browser still reports "online" while a
		// request can hang for minutes with the save button spinning.
		var ctrl = typeof AbortController === "function" ? new AbortController() : null;
		var timer = ctrl ? setTimeout(function () { ctrl.abort(); }, 10000) : 0;
		fetch("/api/entries/precheck?" + params.toString(), { credentials: "same-origin", signal: ctrl ? ctrl.signal : undefined })
			.then(function (r) { clearTimeout(timer); return r.ok ? r.json() : {}; })
			.then(function (d) { if (!d.warn || window.confirm(d.warn)) go(); else releaseButton(); })
			.catch(function () {
				clearTimeout(timer);
				// Never block saving on a network hiccup — but a POST now would die the
				// same way and lose the booking. offline.js queues it under its retry key
				// instead; without offline.js (no IndexedDB) the classic submit remains.
				if (typeof form.treckrrQueue === "function") form.treckrrQueue();
				else go();
			});
	});
	// A Back-restored page keeps the "precheck passed" marker of the booking it
	// already saved; the next booking must run its own precheck.
	window.addEventListener("pageshow", function (e) {
		if (e.persisted) { form.dataset.checked = ""; form.dataset.checking = ""; }
	});

	// When the user cancels the plausibility confirm, the booking is NOT submitted,
	// so undo app.js's spinner/disabled state and let them edit and retry.
	function releaseButton() {
		form.dataset.checking = "";
		form.dataset.submitting = "";
		form.querySelectorAll("button[type='submit'].is-submitting, button[type='submit'][aria-busy='true']").forEach(function (b) {
			b.classList.remove("is-submitting"); b.removeAttribute("aria-busy"); b.disabled = form.hasAttribute("data-booking-locked");
		});
	}

	// Ctrl/Cmd+Enter saves the booking from anywhere in the form. Routes through
	// requestSubmit() so the normal submit path (plausibility precheck + double-submit
	// guard) runs exactly as a click on "Buchung speichern" would — never a raw submit.
	form.addEventListener("keydown", function (e) {
		if ((e.ctrlKey || e.metaKey) && (e.key === "Enter" || e.keyCode === 13)) {
			e.preventDefault();
			if (form.dataset.submitting === "1" || form.dataset.checking === "1") return; // a save is already in flight
			// requestSubmit() so the plausibility precheck + double-submit guard run,
			// exactly as a click would. NO form.submit() fallback: a raw submit would
			// skip those handlers (the thing this shortcut must never do). requestSubmit
			// is supported by every browser since ~2020; on an older one Ctrl+Enter is a
			// no-op and the user clicks the button instead.
			if (typeof form.requestSubmit === "function") form.requestSubmit();
		}
	});

	applyMode();
	applyUnit();
})();

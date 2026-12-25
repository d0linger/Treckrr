/** Adds optional client-side interactions to Treckrr's server-rendered pages without external dependencies. */
(function () {
	"use strict";

	/** Returns visible, enabled tab stops for custom dialogs that lack native <dialog> focus handling. */
	function dialogFocusables(root) {
		return Array.prototype.filter.call(root.querySelectorAll(
			'summary, a[href], button:not([disabled]), input:not([disabled]):not([type="hidden"]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])'
		), function (el) { return !el.hidden && el.getClientRects().length > 0; });
	}
	/** Wraps Tab/Shift+Tab at a custom dialog's boundaries; blocks Tab when no focusable control exists. */
	function trapDialogFocus(root, e) {
		if (e.key !== "Tab") return;
		var nodes = dialogFocusables(root);
		if (!nodes.length) { e.preventDefault(); return; }
		var first = nodes[0], last = nodes[nodes.length - 1];
		if (e.shiftKey && document.activeElement === first) { e.preventDefault(); last.focus(); }
		else if (!e.shiftKey && document.activeElement === last) { e.preventDefault(); first.focus(); }
	}
	window.TreckrrDialog = { trapFocus: trapDialogFocus };

	/** Multiplies a quantity by a price and rounds to the cent like money.Amount on the server. Both factors
	 * have at most four decimals, so they are multiplied as whole ten-thousandths: as floating point,
	 * 1.25 × 45.98 falls just below half a cent and would lose that cent. What is left below a whole cent
	 * comes from the last digits alone, because a number does not hold every product above 90 million. */
	window.TreckrrMoney = {
		amount: function (quantity, price) {
			var units = Math.round(quantity * 10000), rate = Math.round(price * 10000), cent = 1000000;
			var rest = (units % cent) * (rate % cent) % cent;
			return (Math.round((units * rate - rest) / cent) + (rest * 2 >= cent ? 1 : 0)) / 100;
		}
	};

	// Theme persistence: mirror the server-chosen theme into localStorage and
	// re-apply it on pages that render without the cookie (login, offline, or a
	// service-worker-cached shell). The cookie remains the primary mechanism.
	(function () {
		var KEY = "treckrr-theme";
		var html = document.documentElement;
		try {
			var stored = localStorage.getItem(KEY);
			var current = html.getAttribute("data-theme") || "auto";
			if (stored) {
				if (current !== stored) html.setAttribute("data-theme", stored);
			} else if (current !== "auto") {
				localStorage.setItem(KEY, current);
			}
		} catch (e) { /* storage unavailable */ }
		document.querySelectorAll("[data-theme-set]").forEach(function (a) {
			a.addEventListener("click", function () {
				try { localStorage.setItem(KEY, a.getAttribute("data-theme-set")); } catch (e) {}
			});
		});
	})();

	// Backup-health dot: tap toggles the popover (hover/focus already reveal it via
	// CSS on desktop). Closes on an outside click or Escape — needed on touch, where
	// there is no hover.
	(function () {
		var wrap = document.querySelector("[data-bk]");
		if (!wrap) return;
		var btn = wrap.querySelector("[data-bk-toggle]");
		if (!btn) return;
		function close() { wrap.classList.remove("is-open"); btn.setAttribute("aria-expanded", "false"); }
		btn.addEventListener("click", function (e) {
			e.stopPropagation();
			var open = wrap.classList.toggle("is-open");
			btn.setAttribute("aria-expanded", open ? "true" : "false");
		});
		document.addEventListener("click", function (e) { if (!wrap.contains(e.target)) close(); });
		document.addEventListener("keydown", function (e) { if (e.key === "Escape") close(); });
	})();

	// Popup menus built on native <details data-popmenu> (e.g. the Beleg "Link"
	// panel): close on outside click or Escape — details alone only toggles on
	// its summary. Presentation only.
	(function () {
		var menus = document.querySelectorAll("details[data-popmenu]");
		if (!menus.length) return;
		function closeAll() { menus.forEach(function (d) { d.removeAttribute("open"); }); }
		document.addEventListener("click", function (e) {
			menus.forEach(function (d) { if (!d.contains(e.target)) d.removeAttribute("open"); });
		});
		document.addEventListener("keydown", function (e) { if (e.key === "Escape") closeAll(); });
	})();

	// Brand mark: keep a farm-machine symbol stable during normal use — F5 and
	// in-app navigation reuse the stored pick — and re-roll it to a different one
	// only on a hard reload (Ctrl+Shift+R), which bypasses the service worker so
	// the page loads uncontrolled. The tab favicon is kept in sync below.
	(function () {
		var uses = document.querySelectorAll(".appbar__brand use, .auth__logo use");
		var MARKS = [
			"m-traktor", "m-anhaenger", "m-kipper", "m-pritsche", "m-rueckewagen",
			"m-ladewagen", "m-mulcher", "m-quad", "m-guellefass", "m-frontlader",
			"m-miststreuer", "m-ballenpresse", "m-feldspritze", "m-saemaschine",
			"m-teleskoplader", "m-kreiselschwader"
		];
		var LKEY = "treckrr-mark";
		// A hard reload bypasses the service worker → the page loads with no
		// controller, whereas F5 and navigation stay controlled. A missing
		// controller alone is NOT proof of that: on a first visit, and whenever
		// registration is blocked (private window, blocked site data, policy),
		// there is never a controller and every plain F5 would look "hard". So only
		// trust the signal once the worker has actually controlled this browser at
		// least once, and otherwise degrade to once-per-session — the same rule
		// used when the browser has no service worker at all.
		var hard = (function () {
			var SEEN = "treckrr-sw-ctrl", SESS = LKEY + "-s";
			if ("serviceWorker" in navigator) {
				var controlled = false;
				try { controlled = !!navigator.serviceWorker.controller; } catch (x) {}
				if (controlled) { try { localStorage.setItem(SEEN, "1"); } catch (e) {} return false; }
				try { if (localStorage.getItem(SEEN) === "1") return true; } catch (e) {}
			}
			try {
				var fresh = !sessionStorage.getItem(SESS);
				if (fresh) sessionStorage.setItem(SESS, "1");
				return fresh;
			} catch (x) { return true; }
		})();
		var last = null;
		try { last = localStorage.getItem(LKEY); } catch (e) { /* storage unavailable */ }
		var pick;
		if (last && MARKS.indexOf(last) >= 0 && !hard) {
			pick = last; // controlled load (F5 / navigation): keep the stored mark
		} else {
			var pool = MARKS.filter(function (m) { return m !== last; });
			pick = pool[Math.floor(Math.random() * pool.length)];
			try { localStorage.setItem(LKEY, pick); } catch (e) {}
		}
		uses.forEach(function (u) { u.setAttribute("href", "#" + pick); });

		// Favicon: render the same machine as a green tile with white lines, so the
		// browser tab matches the in-app logo. Replaces the <link rel="icon"> node
		// (forces browsers to re-read it). data: URI is allowed by img-src.
		try {
			var sym = document.getElementById(pick);
			if (sym) {
				var fav = '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24">'
					+ '<rect width="24" height="24" rx="6" fill="#115638"/>'
					+ '<g fill="none" stroke="#ffffff" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">'
					+ sym.innerHTML + '</g></svg>';
				var href = "data:image/svg+xml," + encodeURIComponent(fav);
				var old = document.querySelector('link[rel="icon"]');
				if (old && old.parentNode) old.parentNode.removeChild(old);
				var link = document.createElement("link");
				link.rel = "icon"; link.type = "image/svg+xml"; link.href = href;
				document.head.appendChild(link);
			}
		} catch (e) { /* keep the static favicon */ }
	})();

	// An explicit invoice selection proposes that document's open amount.
	// Subsequent edits remain possible for partial payments or account credit.
	document.querySelectorAll("[data-payment-invoice]").forEach(function (select) {
		/** Shows only the settlement breakdown of the selected invoice. */
		function showBreakdown() {
			document.querySelectorAll("[data-payment-breakdown]").forEach(function (panel) {
				panel.hidden = panel.getAttribute("data-payment-breakdown") !== select.value;
			});
		}
		select.addEventListener("change", showBreakdown);
		showBreakdown();
		select.addEventListener("change", function () {
			var field = select.form && select.form.querySelector("[data-payment-amount]");
			var option = select.options[select.selectedIndex];
			if (!field || !option) return;
			var amount = option.dataset.remaining || "";
			field.value = /^\d+\.\d{2}$/.test(amount) && Number(amount) > 0 ? amount : "";
		});
	});

	// Payment preview: the open amount of the year account before and after the
	// entered payment. Reads the amount only and registers no submit handler.
	document.querySelectorAll("[data-payment-form]").forEach(function (form) {
		var field = form.querySelector("[data-payment-amount]"), box = form.querySelector("[data-payment-preview]");
		var before = Math.round(Number(form.getAttribute("data-payment-balance")) * 100);
		if (!field || !box || !isFinite(before)) return;
		var skonto = form.querySelector('[name="skonto"]');
		var money = new Intl.NumberFormat("de-DE", { style: "currency", currency: "EUR" });
		function state(cents) {
			if (cents === 0) return "ausgeglichen";
			return (cents > 0 ? "offen " : "Guthaben ") + money.format(Math.abs(cents) / 100);
		}
		function line(label, text, extra) {
			var row = document.createElement("div"); row.className = "booking-preview__balance" + (extra || "");
			var a = document.createElement("span"); a.textContent = label;
			var b = document.createElement("span"); b.textContent = text;
			row.append(a, b); return row;
		}
		function update() {
			var amount = Math.round(Number(field.value) * 100);
			box.replaceChildren();
			if (!field.value || !isFinite(amount) || amount <= 0) { box.hidden = true; return; }
			var after = before - amount;
			box.append(line("Konto bisher", state(before)), line("Konto danach", state(after), " booking-preview__balance--after"));
			function note(text) {
				var p = document.createElement("p"); p.className = "muted small"; p.textContent = text;
				box.appendChild(p);
			}
			if (after < 0 && before > 0) note("Die Zahlung übersteigt den offenen Betrag um " + money.format(-after / 100) + ".");
			// Skonto is booked as a separate credit from the invoice gross; the
			// preview shows the payment alone and says so.
			if (skonto && Number(skonto.value) > 0) note("Skonto ist hier nicht eingerechnet und verringert den offenen Betrag zusätzlich.");
			box.hidden = false;
		}
		// Amount and Skonto as typed; the invoice select fills the amount
		// without an input event, so changes count too.
		form.addEventListener("input", update);
		form.addEventListener("change", update);
		update();
	});

	// Row filtering (Ausbaukarte 76). Text search, an "only open" checkbox and a
	// category select all hide rows of the SAME list, so they share one
	// visibility pass keyed by the target selector — otherwise the last control
	// to fire wins and the other one silently stops working.
	(function () {
		var groups = {}; // target selector -> { search, open, category, empty, count }
		function group(sel) {
			if (!groups[sel]) groups[sel] = { sel: sel };
			return groups[sel];
		}
		document.querySelectorAll("[data-search]").forEach(function (input) {
			var g = group(input.getAttribute("data-search"));
			g.search = input;
			if (input.getAttribute("data-search-empty")) g.empty = document.querySelector(input.getAttribute("data-search-empty"));
			if (input.getAttribute("data-search-count")) g.count = document.querySelector(input.getAttribute("data-search-count"));
		});
		document.querySelectorAll("[data-filter]").forEach(function (sel) {
			group(sel.getAttribute("data-filter")).category = sel;
		});
		var openCb = document.querySelector("[data-open-filter]");

		Object.keys(groups).forEach(function (sel) {
			var g = groups[sel];
			function apply() {
				var q = g.search ? g.search.value.toLowerCase() : "";
				var cat = g.category ? g.category.value : "";
				var onlyOpen = openCb && openCb.checked;
				var shown = 0, total = 0;
				document.querySelectorAll(sel).forEach(function (item) {
					total++;
					var hit = !q || item.textContent.toLowerCase().indexOf(q) >= 0;
					if (hit && cat) hit = (item.getAttribute("data-category") || "") === cat;
					if (hit && onlyOpen && !item.hasAttribute("data-open")) hit = false;
					item.style.display = hit ? "" : "none";
					if (hit) shown++;
				});
				if (g.empty) g.empty.hidden = shown !== 0 || total === 0;
				if (g.count) {
					g.count.textContent = shown === total
						? total + " Einträge"
						: shown + " von " + total + " Einträgen";
				}
			}
			if (g.search) g.search.addEventListener("input", apply);
			if (g.category) g.category.addEventListener("change", apply);
			if (openCb && g.search) openCb.addEventListener("change", apply);
			apply();
		});
	})();

	// Batch invoice totals reflect only the selected, eligible preview rows.
	// Integer cents avoid binary floating-point rounding; the server remains the
	// authority for issuing and revalidates every content hash on submission.
	document.querySelectorAll("[data-batch-invoice]").forEach(function (form) {
		var summary = form.querySelector("[data-batch-summary]");
		var fallback = form.querySelector("[data-batch-fallback]");
		var submit = form.querySelector("[data-batch-submit]");
		if (!summary || !fallback || !submit || typeof BigInt !== "function") return;
		/** Formats integer cents as a German euro amount without float rounding. */
		function money(cents) {
			var negative = cents < BigInt(0);
			var digits = (negative ? -cents : cents).toString().padStart(3, "0");
			return (negative ? "−" : "") + digits.slice(0, -2).replace(/\B(?=(\d{3})+(?!\d))/g, ".") + "," + digits.slice(-2) + " €";
		}
		/** Recomputes the selected count and gross total, gates submit, and returns whether the selection can be issued. */
		function update() {
			var count = 0, total = BigInt(0), valid = true;
			form.querySelectorAll('input[name="neighbor_id"]:checked:not(:disabled)').forEach(function (box) {
				var gross = box.getAttribute("data-invoice-gross") || "";
				if (!/^-?\d+\.\d{2}$/.test(gross)) { valid = false; return; }
				total += BigInt(gross.replace(".", ""));
				count++;
			});
			var label = count + (count === 1 ? " Rechnung" : " Rechnungen") + " ausgewählt · Summe brutto " + money(total);
			summary.textContent = valid ? label : "Auswahlbetrag nicht verfügbar. Bitte die Seite neu laden.";
			summary.hidden = false;
			fallback.hidden = true;
			if (form.dataset.submitting !== "1") submit.disabled = !valid || count === 0;
			var confirmation = label + ". Jetzt endgültig festschreiben? Festgeschriebene Rechnungen können nur per Storno korrigiert werden.";
			submit.setAttribute("data-confirm", confirmation);
			form.setAttribute("data-confirm", confirmation);
			return valid && count > 0;
		}
		form.addEventListener("change", update);
		form.addEventListener("reset", function () { setTimeout(update, 0); });
		window.addEventListener("pageshow", function () { setTimeout(update, 0); });
		// This listener precedes the generic busy/confirmation handlers below.
		form.addEventListener("submit", function (e) {
			if (!update()) { e.preventDefault(); e.stopImmediatePropagation(); }
		});
		update();
	});

	// Carry-over: toggle all neighbour checkboxes at once.
	document.querySelectorAll("[data-carry-toggle-all]").forEach(function (btn) {
		btn.addEventListener("click", function () {
			var form = btn.closest("form");
			if (!form) return;
			var boxes = form.querySelectorAll("[data-carry-check]");
			var anyChecked = Array.prototype.some.call(boxes, function (b) { return b.checked; });
			boxes.forEach(function (b) { b.checked = !anyChecked; });
		});
	});

	// Same-page shortcuts can target a collapsed form disclosure. Open it before
	// the browser follows the hash, then move focus to the first field so the
	// action has an immediate, keyboard-accessible result.
	document.querySelectorAll("[data-open-details]").forEach(function (trigger) {
		trigger.addEventListener("click", function () {
			var selector = trigger.getAttribute("data-open-details");
			if (!selector || selector.charAt(0) !== "#") return;
			var details = document.getElementById(selector.slice(1));
			if (!details || details.tagName !== "DETAILS") return;
			details.open = true;
			var field = details.querySelector("input:not([type='hidden']), select, textarea");
			if (field) requestAnimationFrame(function () { field.focus({ preventScroll: true }); });
		});
	});

	// Client-side validation: German messages, an inline error element and ARIA
	// wiring so screen readers announce the problem (not just a transient native
	// bubble that vanishes on the next click).
	document.querySelectorAll("input, select, textarea").forEach(function (el) {
		function clear() {
			el.classList.remove("is-invalid");
			el.removeAttribute("aria-invalid");
			el.setCustomValidity("");
			var host = el.closest(".field") || el.parentNode;
			var box = host && host.querySelector(".field__err");
			if (box) {
				var remaining = (el.getAttribute("aria-describedby") || "").split(/\s+/).filter(function (id) { return id && id !== box.id; });
				box.remove();
				if (remaining.length) el.setAttribute("aria-describedby", remaining.join(" "));
				else el.removeAttribute("aria-describedby");
			}
		}
		el.addEventListener("invalid", function (e) {
			// Suppress the native validation bubble; the inline .field__err below
			// (wired via aria-describedby) is the visible message. The field stays
			// invalid, so the form still won't submit.
			e.preventDefault();
			var msg = "Bitte dieses Feld ausfüllen.";
			if (!el.validity.valueMissing) {
				var validity = el.validity;
				if (validity.customError) msg = el.validationMessage;
				else if (validity.tooShort) msg = "Bitte mindestens " + el.minLength + " Zeichen eingeben.";
				else if (validity.rangeUnderflow) msg = "Bitte einen Wert ab " + el.min.replace(".", ",") + " eingeben.";
				else if (validity.rangeOverflow) msg = "Bitte höchstens " + el.max.replace(".", ",") + " eingeben.";
				else if (validity.stepMismatch) msg = "Bitte einen Wert in Schritten von " + el.step.replace(".", ",") + " eingeben.";
				else if (validity.typeMismatch && el.type === "email") msg = "Bitte eine gültige E-Mail-Adresse eingeben (z. B. name@hof.at).";
				else if (validity.badInput) msg = "Bitte eine Zahl eingeben.";
				else msg = "Bitte einen gültigen Wert eingeben.";
			}
			el.setCustomValidity(msg);
			el.classList.add("is-invalid");
			el.setAttribute("aria-invalid", "true");
			var host = el.closest(".field") || el.parentNode;
			var box = host.querySelector(".field__err");
			if (!box) {
				box = document.createElement("span");
				box.className = "field__err";
				box.setAttribute("role", "alert");
				if (!el.id) el.id = "f" + Math.random().toString(36).slice(2, 8);
				box.id = el.id + "-err";
				el.setAttribute("aria-describedby", ((el.getAttribute("aria-describedby") || "") + " " + box.id).trim());
				host.appendChild(box);
			}
			box.textContent = msg;
		});
		el.addEventListener("input", clear);
		el.addEventListener("change", clear);
	});

	// A submit button that carries a name only reaches the server while it is
	// enabled and while the submission carries a submitter. Both of those get
	// broken below — the busy state disables the button, and the confirm modal
	// re-sends with form.submit() — so the pair is parked in a hidden field
	// instead. Without this, a form with several named actions (the bulk
	// storno/delete row) arrives with no action at all.
	function carrySubmitter(form, submitter) {
		var old = form.querySelector("input[data-submitter]");
		if (old) old.remove();
		if (!submitter || !submitter.name) return;
		var h = document.createElement("input");
		h.type = "hidden";
		h.name = submitter.name;
		h.value = submitter.value;
		h.setAttribute("data-submitter", "");
		form.appendChild(h);
	}

	// Submit feedback: a POST form that passes validation shows a spinning state
	// on its primary button. Submission still proceeds; the server redirects.
	// Skipped for data-confirm forms (the modal drives those via form.submit()).
	document.querySelectorAll("form").forEach(function (form) {
		if ((form.getAttribute("method") || "").toLowerCase() !== "post") return;
		form.addEventListener("submit", function (e) {
			var asksFirst = form.hasAttribute("data-confirm") ||
				(e.submitter && e.submitter.hasAttribute && e.submitter.hasAttribute("data-confirm"));
			if (asksFirst && form.dataset.confirmed !== "1") return;
			// Block a second submission (double-click or double-Enter) while the
			// first POST is in flight — the server redirects, so this navigates away.
			if (form.dataset.submitting === "1") { e.preventDefault(); return; }
			form.dataset.submitting = "1";
			// The CLICKED submit gets the busy state (e.submitter also covers
			// formaction siblings and ghost-styled submits — selecting by the
			// btn--primary class coupled behavior to styling).
			var btn = (e.submitter && e.submitter.tagName === "BUTTON")
				? e.submitter
				: form.querySelector("button[type='submit']");
			carrySubmitter(form, e.submitter);
			if (btn) { btn.classList.add("is-submitting"); btn.setAttribute("aria-busy", "true"); btn.disabled = true; }
		});
	});

	// Confirm destructive actions with a modern modal dialog (falls back to
	// native confirm when <dialog> is unsupported).
	var modal = document.getElementById("confirmModal");
	var msgEl = modal ? modal.querySelector("[data-modal-msg]") : null;
	var inputEl = modal ? modal.querySelector("[data-modal-input]") : null;
	var okBtn = modal ? modal.querySelector("[data-modal-ok]") : null;
	// Optional checkbox row (data-confirm-check): "also apply to the linked
	// booking?" — the answer lands in the form field named by
	// data-confirm-check-name ("1" = yes, "" = no).
	var checkWrap = modal ? modal.querySelector("[data-modal-check]") : null;
	var checkInput = modal ? modal.querySelector("[data-modal-check-input]") : null;
	var checkLabel = modal ? modal.querySelector("[data-modal-check-label]") : null;
	var pendingCheckName = null;
	var pendingForm = null;

	if (modal && typeof modal.showModal === "function") {
		modal.addEventListener("close", function () {
			var form = pendingForm;
			pendingForm = null;
			if (modal.returnValue === "confirm" && form) {
				// Copy an optional reason (e.g. void reason) into the form before submit.
				if (inputEl && !inputEl.hidden) {
					var target = form.querySelector("input[name='reason']");
					if (target) target.value = inputEl.value.trim();
				}
				// Copy the checkbox answer (e.g. cascade over a linked booking).
				if (checkWrap && !checkWrap.hidden && pendingCheckName) {
					var ct = form.querySelector("input[name='" + pendingCheckName + "']");
					if (ct) ct.value = (checkInput && checkInput.checked) ? "1" : "";
				}
				form.dataset.confirmed = "1";
				// form.submit() fires no submit event, so the double-submit lock
				// below never arms for confirmed POSTs — arm it here and give the
				// triggering button the same busy feedback as plain forms, or a
				// second click would fire a SECOND, unconfirmed POST.
				form.dataset.submitting = "1";
				var sb = form.querySelector("button[type='submit'], button:not([type])");
				if (sb) { sb.classList.add("is-submitting"); sb.setAttribute("aria-busy", "true"); sb.disabled = true; }
				form.submit(); // does not re-trigger the submit listener
			}
			// Never leak a typed reason (or its label) into the next modal.
			if (inputEl) inputEl.value = "";
			pendingCheckName = null;
		});
		// Enter inside the reason field must CONFIRM: the dialog's implicit
		// submission picks its FIRST submit button, which is "Abbrechen" — the
		// user would type a reason, hit Enter, and silently cancel.
		if (inputEl && okBtn) {
			inputEl.addEventListener("keydown", function (e) {
				// Ignore the Enter that COMMITS an IME composition (isComposing /
				// legacy keyCode 229) — otherwise finishing a German word by
				// pressing Enter would confirm the storno before the reason is done.
				if (e.key === "Enter" && !e.isComposing && e.keyCode !== 229) {
					e.preventDefault();
					okBtn.click();
				}
			});
		}
	}

	// bfcache: a Back-restored page keeps dataset flags and button locks from
	// the previous visit — confirmed forms would bypass the modal and locked
	// forms would swallow every submit. Re-arm on restore.
	window.addEventListener("pageshow", function (e) {
		if (!e.persisted) return;
		document.querySelectorAll("form").forEach(function (f) {
			delete f.dataset.confirmed;
			delete f.dataset.submitting;
		});
		document.querySelectorAll("button.is-submitting").forEach(function (b) {
			b.classList.remove("is-submitting");
			b.disabled = false;
			b.removeAttribute("aria-busy");
		});
	});

	// The message and the optional reason prompt come from the SUBMITTER when it
	// carries them, otherwise from the form — so one form can ask a different
	// question per action.
	function confirmAttrs(form, submitter) {
		if (submitter && submitter.hasAttribute && submitter.hasAttribute("data-confirm")) {
			return {
				message: submitter.getAttribute("data-confirm"),
				reason: submitter.getAttribute("data-confirm-reason"),
				check: submitter.getAttribute("data-confirm-check"),
				checkName: submitter.getAttribute("data-confirm-check-name"),
			};
		}
		return {
			message: form.getAttribute("data-confirm"),
			reason: form.getAttribute("data-confirm-reason"),
			check: form.getAttribute("data-confirm-check"),
			checkName: form.getAttribute("data-confirm-check-name"),
		};
	}

	// Auto-submitting selects (the Preisvergleich basis picker). Dropped by
	// accident in the filter rewrite while the attribute stayed in the markup.
	document.querySelectorAll("select[data-autosubmit]").forEach(function (sel) {
		sel.addEventListener("change", function () {
			if (sel.form) sel.form.submit();
		});
	});

	// The question sits either on the form or on one of its buttons (one form,
	// several actions asking different things). Collected by hand rather than with
	// ":has()": an engine without it rejects the whole selector list as a
	// SyntaxError, which aborts this file and takes every confirmation with it —
	// including the irreversible Festschreibung, which would then submit silently.
	var confirmForms = [];
	document.querySelectorAll("form[data-confirm], button[data-confirm]").forEach(function (el) {
		var f = el.tagName === "FORM" ? el : el.form;
		if (f && confirmForms.indexOf(f) < 0) confirmForms.push(f);
	});
	confirmForms.forEach(function (form) {
		form.addEventListener("submit", function (e) {
			if (form.dataset.confirmed === "1") return;
			var attrs = confirmAttrs(form, e.submitter);
			if (!attrs.message) return; // this action asks nothing
			var message = attrs.message;
			var reasonLabel = attrs.reason;
			if (!modal || typeof modal.showModal !== "function") {
				if (!window.confirm(message)) { e.preventDefault(); return; }
				// Native fallback: prompt for the reason if one was requested;
				// cancelling the prompt aborts the whole action (parity with
				// Abbrechen/ESC in the modal path).
				if (reasonLabel !== null) {
					var v = window.prompt(reasonLabel);
					if (v === null) { e.preventDefault(); return; }
					var target = form.querySelector("input[name='reason']");
					if (target) target.value = v.trim();
				}
				// Checkbox question: OK = also apply to the linked booking.
				if (attrs.check) {
					var ctf = form.querySelector("input[name='" + (attrs.checkName || "cascade") + "']");
					if (ctf) ctf.value = window.confirm(attrs.check) ? "1" : "";
				}
				return;
			}
			e.preventDefault();
			carrySubmitter(form, e.submitter);
			pendingForm = form;
			if (msgEl) msgEl.textContent = message;
			if (okBtn) {
				// Destructive intent: declared per form (data-confirm-danger) or
				// derived from a danger-styled button inside it, so a forgotten
				// tag cannot silently soften a delete. The OK button's static
				// btn--primary plus this toggle yields the filled crimson (F1).
				var danger = form.hasAttribute("data-confirm-danger") ||
					!!form.querySelector(".btn--danger, .iconact--danger");
				okBtn.classList.toggle("btn--danger", danger);
			}
			if (inputEl) {
				if (reasonLabel !== null) {
					inputEl.hidden = false;
					inputEl.placeholder = reasonLabel;
					inputEl.setAttribute("aria-label", reasonLabel);
					inputEl.value = "";
				} else {
					inputEl.hidden = true;
				}
			}
			if (checkWrap) {
				if (attrs.check) {
					checkWrap.hidden = false;
					if (checkLabel) checkLabel.textContent = attrs.check;
					// Checked by default: the pair was booked as ONE Einsatz, so
					// acting on both is the expected case; unticking narrows it.
					if (checkInput) checkInput.checked = true;
					pendingCheckName = attrs.checkName || "cascade";
				} else {
					checkWrap.hidden = true;
					pendingCheckName = null;
				}
			}
			modal.returnValue = "";
			modal.showModal();
			if (inputEl && !inputEl.hidden) inputEl.focus();
		});
	});


	// Time helper on the booking form: "Von – Bis minus Pause", or a stopwatch that
	// survives reloads and app switches, fills the existing hours field. Its inputs
	// carry no name, so the submitted form, the draft store and the offline queue
	// never see them and the stacked submit handlers stay untouched.
	document.querySelectorAll("[data-time-helper]").forEach(function (box) {
		var form = box.closest("form");
		var hours = form && form.querySelector("[data-hours]");
		if (!hours) return;
		var from = box.querySelector("[data-time-from]"), to = box.querySelector("[data-time-to]"),
			pause = box.querySelector("[data-time-break]"), status = box.querySelector("[data-time-status]"),
			toggle = box.querySelector("[data-stopwatch-toggle]"), display = box.querySelector("[data-stopwatch-display]"),
			discard = box.querySelector("[data-stopwatch-reset]");
		var uid = document.querySelector('meta[name="user-id"]');
		var key = "treckrr-stopwatch-" + (uid ? uid.content : "anon");
		var memo = null, timer = null; // memo keeps the stopwatch when storage is blocked
		/** Parses "HH:MM" from a time input into minutes after midnight, or null. */
		function minutesOf(value) {
			var m = /^(\d{1,2}):(\d{2})/.exec(value || "");
			return m ? Number(m[1]) * 60 + Number(m[2]) : null;
		}
		/** Formats whole minutes as "2 h 20 min". */
		function duration(minutes) { return Math.floor(minutes / 60) + " h " + (minutes % 60) + " min"; }
		/** Writes the minutes as decimal hours (two places, at least 0.01) and lets the price preview react. */
		function apply(minutes) {
			var h = Math.max(0.01, Math.round(minutes / 60 * 100) / 100);
			hours.value = h.toFixed(2);
			hours.dispatchEvent(new Event("input", { bubbles: true }));
			hours.dispatchEvent(new Event("change", { bubbles: true }));
			status.textContent = duration(minutes) + " → " + h.toFixed(2).replace(".", ",") + " h übernommen.";
		}
		/** Applies Von – Bis minus Pause once both times are set; a Bis before Von crosses midnight. */
		function fromRange() {
			var a = minutesOf(from.value), b = minutesOf(to.value);
			if (a === null || b === null) return;
			var span = b - a;
			if (span <= 0) span += 1440;
			var rest = Math.max(0, Math.floor(Number(pause.value) || 0));
			if (rest >= span) { status.textContent = "Die Pause ist so lang wie die Arbeitszeit oder länger."; return; }
			apply(span - rest);
		}
		[from, to, pause].forEach(function (el) { el.addEventListener("input", fromRange); el.addEventListener("change", fromRange); });
		/** Returns the running stopwatch {start} from storage or memory, or null. */
		function running() {
			try {
				var saved = JSON.parse(localStorage.getItem(key) || "null");
				if (saved && typeof saved.start === "number" && saved.start <= Date.now()) return saved;
			} catch (e) { /* storage blocked: fall back to this page's memory */ }
			return memo;
		}
		/** Persists the stopwatch so another tab or a reload continues it. */
		function store(value) {
			memo = value;
			try {
				if (value) localStorage.setItem(key, JSON.stringify(value)); else localStorage.removeItem(key);
			} catch (e) { /* private mode: the stopwatch lasts this page only */ }
		}
		/** Formats elapsed milliseconds as H:MM:SS. */
		function clock(ms) {
			var s = Math.max(0, Math.floor(ms / 1000)), m = Math.floor(s % 3600 / 60), r = s % 60;
			return Math.floor(s / 3600) + ":" + (m < 10 ? "0" : "") + m + ":" + (r < 10 ? "0" : "") + r;
		}
		/** Formats a Date as HH:MM for the time inputs. */
		function hhmm(d) { return (d.getHours() < 10 ? "0" : "") + d.getHours() + ":" + (d.getMinutes() < 10 ? "0" : "") + d.getMinutes(); }
		/** Syncs button label, discard button and the ticking display with the stopwatch state. */
		function render() {
			var run = running();
			toggle.textContent = run ? "Stoppuhr anhalten und übernehmen" : "Stoppuhr starten";
			toggle.setAttribute("aria-pressed", run ? "true" : "false");
			discard.hidden = !run;
			display.textContent = clock(run ? Date.now() - run.start : 0);
			if (run && !timer) timer = setInterval(render, 1000);
			if (!run && timer) { clearInterval(timer); timer = null; }
		}
		toggle.addEventListener("click", function () {
			var run = running();
			if (!run) {
				store({ start: Date.now() });
				status.textContent = "Stoppuhr läuft seit " + hhmm(new Date()) + " Uhr, auch wenn die Seite geschlossen wird.";
			} else {
				var minutes = Math.max(1, Math.round((Date.now() - run.start) / 60000));
				from.value = hhmm(new Date(run.start));
				to.value = hhmm(new Date());
				pause.value = "";
				store(null);
				apply(minutes);
			}
			render();
		});
		discard.addEventListener("click", function () { store(null); status.textContent = "Stoppuhr verworfen."; render(); });
		window.addEventListener("storage", function (e) {
			if (e.key === key || e.key === null) {
				memo = null;
				render();
			}
		});
		if (running()) box.open = true;
		render();
	});

	// Share target picker: photos shared into the installed app wait in
	// IndexedDB (written by sw.js). They are moved into the form's file input
	// and uploaded through the normal booking photo route, CSRF included.
	//
	// Only the writer identified at share intake can preview the parked files.
	// Legacy shares without an owner must be discarded and shared again.
	document.querySelectorAll("[data-share-target]").forEach(function (root) {
		var form = root.querySelector("[data-share-form]");
		if (!form || !("indexedDB" in window) || typeof DataTransfer !== "function") return;
		var input = form.querySelector("[data-share-files]"), preview = root.querySelector("[data-share-preview]"),
			empty = root.querySelector("[data-share-empty]"), thumbs = root.querySelector("[data-share-thumbs]"),
			foreign = root.querySelector("[data-share-foreign]");
		var userMeta = document.querySelector('meta[name="user-id"]'), me = userMeta && userMeta.content ? userMeta.content : "";
		var parkedAt = null, parkedID = null, uploading = false;
		var shareErrors = {
			"too-large": "Die Fotos sind zusammen zu groß. Bitte in Gruppen von höchstens 11 MiB teilen und jede Gruppe zuerst anhängen.",
			empty: "Es wurden keine Fotos übernommen. Bitte Fotos in der Galerie auswählen und erneut teilen.",
			"too-many": "Die neuen Fotos wurden nicht übernommen. Bitte höchstens 10 Fotos auf einmal teilen. Bereits wartende Fotos bleiben erhalten.",
			unsupported: "Die neuen Dateien wurden nicht übernommen. Bitte nur JPEG-, PNG- oder GIF-Fotos teilen. Bereits wartende Fotos bleiben erhalten.",
			pending: "Die neuen Fotos wurden nicht übernommen, weil noch andere Fotos auf diesem Gerät warten. Bitte diese zuerst anhängen oder verwerfen und die neuen Fotos danach erneut teilen.",
			storage: "Die neuen Fotos konnten auf diesem Gerät nicht gespeichert werden. Bitte erneut teilen oder direkt in der Buchung anhängen."
		};
		var shareError = new URLSearchParams(window.location.search).get("share-error");
		if (Object.prototype.hasOwnProperty.call(shareErrors, shareError)) {
			var warning = document.createElement("p");
			warning.className = "flash flash--error";
			warning.setAttribute("role", "alert");
			warning.textContent = shareErrors[shareError];
			root.insertBefore(warning, form);
		}
		var status = document.createElement("p");
		status.className = "muted small";
		status.setAttribute("role", "status");
		root.appendChild(status);
		/** Runs one request against the parked-share store and resolves with its result. */
		function withStore(mode, work) {
			return new Promise(function (resolve, reject) {
				var open = indexedDB.open("treckrr-share", 1);
				open.onupgradeneeded = function () { open.result.createObjectStore("pending"); };
				open.onerror = function () { reject(open.error); };
				open.onsuccess = function () {
					var db = open.result, tx = db.transaction("pending", mode), req = work(tx.objectStore("pending"));
					tx.oncomplete = function () { db.close(); resolve(req ? req.result : undefined); };
					tx.onerror = function () { db.close(); reject(tx.error); };
					tx.onabort = function () { db.close(); reject(tx.error); };
				};
			});
		}
		/** Removes only the displayed share; another tab may have parked newer photos. */
		function forget() {
			return withStore("readwrite", function (store) {
				var req = store.get("shared");
				req.onsuccess = function () {
					var current = req.result;
					if (current && (parkedID ? current.id === parkedID : !current.id && current.at === parkedAt)) store.delete("shared");
				};
				return req;
			});
		}
		withStore("readonly", function (store) {
			return store.get("shared");
		}).then(function (record) {
			var files = record && Array.isArray(record.files) ? record.files : [];
			if (!files.length) return;
			parkedAt = record.at;
			parkedID = record.id || null;
			if (!me || record.user !== me) {
				if (foreign) foreign.hidden = false;
				empty.hidden = true;
				return;
			}
			// Earlier workers parked batches above the attachment request limit.
			// Keep discard available without decoding previews or offering a doomed upload.
			if (files.reduce(function (sum, file) { return sum + file.blob.size; }, 0) > 11 * 1024 * 1024) {
				empty.hidden = true;
				form.hidden = false;
				var targets = form.querySelector("fieldset");
				if (targets) targets.hidden = true;
				form.querySelector('button[type="submit"]').disabled = true;
				status.textContent = shareErrors["too-large"] + " Diese wartende Gruppe bitte zuerst verwerfen.";
				return;
			}
			var list = new DataTransfer();
			files.forEach(function (f, i) {
				var file = new File([f.blob], f.name || ("foto-" + (i + 1) + ".jpg"), { type: f.type || "image/jpeg" });
				list.items.add(file);
				var img = document.createElement("img");
				img.alt = file.name;
				img.width = 96;
				img.height = 96;
				thumbs.appendChild(img);
				function unavailable() {
					var hint = document.createElement("span");
					hint.className = "muted small";
					hint.textContent = file.name + " – Vorschau nicht verfügbar";
					if (img.parentNode === thumbs) thumbs.replaceChild(hint, img);
				}
				// The image policy permits data URLs; the original file stays in
				// the form and parked store even if its preview cannot be read.
				var reader = new FileReader();
				reader.onload = function () {
					if (typeof reader.result === "string") img.src = reader.result;
					else unavailable();
				};
				reader.onerror = reader.onabort = img.onerror = unavailable;
				try { reader.readAsDataURL(file); } catch (e) { unavailable(); }
			});
			input.files = list.files;
			root.querySelector("[data-share-count]").textContent = files.length + (files.length === 1 ? " Foto" : " Fotos") + " bereit";
			preview.hidden = false;
			form.hidden = false;
			empty.hidden = true;
		}).catch(function () { /* nothing parked or storage blocked: the empty hint stays */ });
		form.addEventListener("submit", function (e) {
			e.preventDefault();
			if (uploading) return;
			var target = form.querySelector('input[name="target"]:checked');
			var targetValue = target ? target.value : "";
			var entry = /^\/entries\/([1-9]\d*)\/photos$/.exec(targetValue);
			if (!entry || entry[0] !== targetValue || !input.files.length) return;
			// Keep upload and navigation bound to this entry across asynchronous work.
			var entryPath = "/entries/" + encodeURIComponent(entry[1]);
			uploading = true;
			var buttons = form.querySelectorAll("button");
			buttons.forEach(function (button) { button.disabled = true; });
			status.textContent = "Fotos werden angehängt …";
			fetch(entryPath + "/photos", { method: "POST", body: new FormData(form), credentials: "same-origin", redirect: "error",
				headers: { "X-Treckrr-Share-Upload": "1" } }).then(function (response) {
				return response.json().then(function (result) {
					if (!response.ok || result.uploaded !== true) throw new Error(result.message || "Upload fehlgeschlagen.");
				});
			}).then(function () {
				return forget();
			}).then(function () {
				window.location.href = entryPath + "/edit";
			}).catch(function () {
				status.textContent = "Die Fotos bleiben auf diesem Gerät erhalten. Bitte Anmeldung, Verbindung und Bildformat (JPEG, PNG oder GIF) prüfen und erneut versuchen. Bereits gespeicherte Fotos werden beim erneuten Versuch nicht doppelt angehängt.";
				uploading = false;
				buttons.forEach(function (button) { button.disabled = false; });
			});
		});
		root.querySelectorAll("[data-share-discard]").forEach(function (discard) {
			discard.addEventListener("click", function () {
				discard.disabled = true;
				forget().then(function () { window.location.href = "/buchungen"; }, function () {
					discard.disabled = false;
					status.textContent = "Die Fotos konnten auf diesem Gerät nicht gelöscht werden. Bitte erneut verwerfen.";
				});
			});
		});
	});

	// On-site signature (Ausbaukarte II #22). Draws with pointer events and keeps
	// the PNG in a hidden field, so the booking POST, the offline queue and the
	// replay carry it like any other control. No submit handler: the booking form
	// already stacks several, and the pad only writes field values.
	document.querySelectorAll("[data-signature-pad]").forEach(function (pad) {
		var canvas = pad.querySelector("canvas"), data = pad.querySelector("[data-signature-data]"), at = pad.querySelector("[data-signature-at]");
		var ctx = canvas.getContext("2d"), drawing = false, last = null;
		function reset() {
			ctx.clearRect(0, 0, canvas.width, canvas.height);
			data.value = "";
			at.value = "";
		}
		function point(e) {
			var rect = canvas.getBoundingClientRect();
			return { x: (e.clientX - rect.left) * canvas.width / rect.width, y: (e.clientY - rect.top) * canvas.height / rect.height };
		}
		ctx.lineWidth = 3;
		ctx.lineCap = "round";
		ctx.lineJoin = "round";
		ctx.strokeStyle = "#111";
		canvas.addEventListener("pointerdown", function (e) {
			e.preventDefault();
			drawing = true;
			last = point(e);
			canvas.setPointerCapture(e.pointerId);
			ctx.beginPath();
			ctx.arc(last.x, last.y, ctx.lineWidth / 2, 0, Math.PI * 2);
			ctx.fillStyle = ctx.strokeStyle;
			ctx.fill();
		});
		canvas.addEventListener("pointermove", function (e) {
			if (!drawing) return;
			var p = point(e);
			ctx.beginPath();
			ctx.moveTo(last.x, last.y);
			ctx.lineTo(p.x, p.y);
			ctx.stroke();
			last = p;
		});
		function finish() {
			if (!drawing) return;
			drawing = false;
			data.value = canvas.toDataURL("image/png");
			at.value = new Date().toISOString();
		}
		canvas.addEventListener("pointerup", finish);
		canvas.addEventListener("pointercancel", finish);
		pad.querySelector("[data-signature-clear]").addEventListener("click", reset);
		var form = pad.closest("form");
		if (form) form.addEventListener("reset", reset);
	});

	// Field picker (Ausbaukarte II #29): "Anderes Feld" reveals the free-text
	// name. Value-only like the other helpers; no submit handler.
	document.querySelectorAll("[data-field-select]").forEach(function (select) {
		var text = select.closest("[data-field-picker]").querySelector("[data-field-text]");
		if (!text) return;
		function sync() { text.hidden = select.value !== "other"; }
		select.addEventListener("change", sync);
		sync();
	});

	// Segmented choice: a short <select data-seg> is shown as a row of plates.
	// The select stays the form control and the source of truth, so scripts,
	// drafts and offline replay keep reading and setting it; the plates mirror
	// its value and write back through ordinary input/change events. Scripts
	// that set the value without an event announce it with "seg:sync".
	var segSeq = 0;
	document.querySelectorAll("select[data-seg]").forEach(function (select) {
		var options = Array.prototype.filter.call(select.options, function (o) { return !o.hidden && !o.disabled; });
		if (options.length < 2 || options.length > 5) return;
		var label = select.closest("label");
		var caption = label && label.querySelector("span");
		var group = document.createElement("span");
		group.className = "seg" + (select.getAttribute("data-seg") === "four" ? " seg--four" : "");
		group.setAttribute("role", "radiogroup");
		if (caption) {
			if (!caption.id) caption.id = "seg-label-" + (++segSeq);
			group.setAttribute("aria-labelledby", caption.id);
		}
		// Short plate labels are listed on the select ("value=Label|value=Label"),
		// so the option tags stay exactly as the server renders them.
		var brief = Object.create(null);
		(select.getAttribute("data-seg-labels") || "").split("|").forEach(function (pair) {
			var at = pair.indexOf("=");
			if (at > 0) brief[pair.slice(0, at)] = pair.slice(at + 1);
		});
		var buttons = options.map(function (option) {
			var button = document.createElement("button");
			button.type = "button";
			button.className = "seg__item";
			button.setAttribute("role", "radio");
			button.textContent = brief[option.value] || option.textContent;
			if (brief[option.value]) button.title = option.textContent;
			button.addEventListener("click", function () { pick(option.value); });
			group.appendChild(button);
			return button;
		});
		function sync() {
			var current = -1;
			buttons.forEach(function (button, i) {
				var on = options[i].value === select.value;
				if (on) current = i;
				button.setAttribute("aria-checked", on ? "true" : "false");
				button.tabIndex = on ? 0 : -1;
				button.disabled = select.disabled;
			});
			if (current < 0) buttons[0].tabIndex = 0;
		}
		function pick(value) {
			if (select.disabled) return;
			if (select.value !== value) {
				select.value = value;
				select.dispatchEvent(new Event("input", { bubbles: true }));
				select.dispatchEvent(new Event("change", { bubbles: true }));
			}
			sync();
			for (var i = 0; i < options.length; i++) if (options[i].value === value) buttons[i].focus();
		}
		group.addEventListener("keydown", function (e) {
			var at = buttons.indexOf(document.activeElement);
			var step = e.key === "ArrowRight" || e.key === "ArrowDown" ? 1 : e.key === "ArrowLeft" || e.key === "ArrowUp" ? -1 : 0;
			if (at < 0 || !step) return;
			e.preventDefault();
			pick(options[(at + step + options.length) % options.length].value);
		});
		select.addEventListener("change", sync);
		select.addEventListener("seg:sync", sync);
		if (select.form) select.form.addEventListener("reset", function () { setTimeout(sync, 0); });
		select.classList.add("seg-source");
		select.setAttribute("aria-hidden", "true");
		select.tabIndex = -1;
		select.insertAdjacentElement("afterend", group);
		// The label text now names the plates; a click on it must not move focus
		// to the select that left the visual flow.
		if (label) label.addEventListener("click", function (e) {
			if (group.contains(e.target) || e.target === select) return;
			e.preventDefault();
			for (var i = 0; i < buttons.length; i++) if (buttons[i].tabIndex === 0) { buttons[i].focus(); break; }
		});
		sync();
	});

	// List order (dashboard neighbours): a select reorders the rows of one list
	// by a data-sort-* value. Favourites stay on top, as favorites.js puts them
	// there; "Standard" is the order the server rendered.
	document.querySelectorAll("[data-list-sort]").forEach(function (select) {
		var rows = Array.prototype.slice.call(document.querySelectorAll(select.getAttribute("data-list-sort")));
		if (!rows.length) return;
		var list = rows[0].parentNode, text = new Intl.Collator("de");
		function favourite(row) { return row.querySelector("[data-favorite-toggle].is-favorite") ? 0 : 1; }
		function apply() {
			var key = select.value;
			rows.slice().sort(function (a, b) {
				var top = favourite(a) - favourite(b);
				if (top) return top;
				if (key === "name") return text.compare(a.getAttribute("data-sort-name") || "", b.getAttribute("data-sort-name") || "");
				if (key) {
					var diff = Number(b.getAttribute("data-sort-" + key)) - Number(a.getAttribute("data-sort-" + key));
					if (diff) return diff;
				}
				return rows.indexOf(a) - rows.indexOf(b);
			}).forEach(function (row) { list.appendChild(row); });
		}
		select.addEventListener("change", apply);
		// favorites.js reorders the list on its own (toggle, sync); a chosen
		// order is laid over the result again.
		list.addEventListener("favorites:sorted", function () { if (select.value) apply(); });
	});

	// List state: search text, filter and order of a list survive leaving the
	// page and coming back within the same browser tab. Kept per signed-in
	// account, so the next account in the same tab starts fresh. Restored once
	// all deferred scripts have run, so the favourites are already in place.
	document.querySelectorAll("[data-list-state]").forEach(function (box) {
		var account = document.querySelector('meta[name="user-id"]');
		if (!account || !account.content) return;
		var key = "treckrr-list:" + account.content + ":" + box.getAttribute("data-list-state");
		var anchors = (box.getAttribute("data-list-anchors") || "").split(" ").filter(Boolean);
		var fields = Array.prototype.slice.call(box.querySelectorAll("input[type=search], select"));
		function save() {
			try { sessionStorage.setItem(key, JSON.stringify(fields.map(function (f) { return f.value; }))); } catch (e) { /* storage unavailable */ }
		}
		function restore() {
			var stored;
			try { stored = JSON.parse(sessionStorage.getItem(key) || "null"); } catch (e) { stored = null; }
			if (!Array.isArray(stored) || stored.length !== fields.length) return;
			fields.forEach(function (field, i) {
				// Dispatched even when the browser already put the value back
				// (history navigation): the list has not been ordered yet.
				if (typeof stored[i] === "string") set(field, stored[i]);
			});
		}
		function set(field, value) {
			field.value = value;
			if (field.value !== value) return; // option no longer exists
			field.dispatchEvent(new Event(field.tagName === "SELECT" ? "change" : "input", { bubbles: true }));
			field.dispatchEvent(new Event("seg:sync"));
		}
		// A link that targets the list (data-list-anchors) must find every row.
		function targeted(hash) { return anchors.indexOf(decodeURIComponent(hash.slice(1))) >= 0; }
		function reset() {
			fields.forEach(function (field) {
				var initial = field.tagName === "SELECT" && field.options.length ? field.options[0].value : "";
				if (field.value !== initial) set(field, initial);
			});
			save();
		}
		box.addEventListener("input", save);
		box.addEventListener("change", save);
		// Same-document links reload nothing, also when the hash is already set.
		document.addEventListener("click", function (e) {
			var link = e.target instanceof Element ? e.target.closest("a[href]") : null;
			if (!link) return;
			var url = new URL(link.href, location.href);
			if (url.origin === location.origin && url.pathname === location.pathname && url.search === location.search && targeted(url.hash)) reset();
		});
		window.addEventListener("hashchange", function () { if (targeted(location.hash)) reset(); });
		if (targeted(location.hash)) { save(); return; }
		// Deferred scripts run before DOMContentLoaded, favorites.js after this file.
		if (document.readyState === "complete") restore(); else document.addEventListener("DOMContentLoaded", restore);
	});
	// Recovery-code gate: "Fertig" stays disabled until the user confirms they
	// saved the codes. Without JS the link works normally (no lockout).
	(function () {
		var chk = document.querySelector("[data-gate-check]");
		var done = document.querySelector("[data-gate-done]");
		if (!chk || !done) return;
		function sync() {
			done.classList.toggle("is-disabled", !chk.checked);
			done.setAttribute("aria-disabled", chk.checked ? "false" : "true");
		}
		done.addEventListener("click", function (e) { if (!chk.checked) e.preventDefault(); });
		chk.addEventListener("change", sync);
		sync();
	})();

	// Password visibility toggles (the "eye").
	document.querySelectorAll("[data-pw-toggle]").forEach(function (btn) {
		btn.addEventListener("click", function () {
			var wrap = btn.closest(".pwwrap");
			var input = wrap && wrap.querySelector("input");
			if (!input) return;
			var show = input.type === "password";
			input.type = show ? "text" : "password";
			btn.setAttribute("aria-pressed", show ? "true" : "false");
			btn.setAttribute("aria-label", show ? "Passwort verbergen" : "Passwort anzeigen");
		});
	});

	// Live "passwords match" indicator on the change-password form. The server
	// re-checks the match; this is comfort feedback only.
	(function () {
		var np = document.querySelector("[data-pw-new]");
		var cp = document.querySelector("[data-pw-confirm]");
		var out = document.querySelector("[data-pw-match]");
		if (!np || !cp || !out) return;
		function check() {
			if (!cp.value) { out.textContent = ""; out.className = "pw-match"; cp.setCustomValidity(""); return; }
			var ok = np.value === cp.value;
			out.textContent = ok ? "Stimmt überein" : "Passwörter stimmen nicht überein";
			out.className = "pw-match " + (ok ? "pw-match--ok" : "pw-match--no");
			cp.setCustomValidity(ok ? "" : "Die Passwörter stimmen nicht überein.");
		}
		np.addEventListener("input", check);
		cp.addEventListener("input", check);
	})();

	// Generic copy-to-clipboard: [data-copy="#target"] copies the target's text.
	// Falls back to execCommand for non-secure (plain-HTTP) contexts where the
	// async clipboard API is unavailable — same pattern as recovery.js.
	document.querySelectorAll("[data-copy]").forEach(function (btn) {
		// Capture the original label once, so a second click within the flash
		// window restores it rather than pinning a transient "Kopiert ✓".
		var orig = btn.innerHTML;
		var timer = null;
		var flash = function (label) {
			btn.textContent = label;
			if (timer) clearTimeout(timer);
			timer = setTimeout(function () { btn.innerHTML = orig; timer = null; }, 1500);
		};
		btn.addEventListener("click", function () {
			var target = document.querySelector(btn.getAttribute("data-copy"));
			if (!target) return;
			var text = target.textContent.trim();
			var done = function () { flash("Kopiert ✓"); };
			// Fallback for non-secure (plain-HTTP) contexts. Only report success
			// when execCommand actually copied; a false return or a thrown error
			// shows a failure message instead of a misleading "Kopiert ✓".
			var fallback = function () {
				var ta = document.createElement("textarea");
				ta.value = text; document.body.appendChild(ta); ta.select();
				var ok = false;
				try { ok = document.execCommand("copy"); } catch (e) { ok = false; }
				document.body.removeChild(ta);
				ok ? done() : flash("Fehlgeschlagen");
			};
			if (navigator.clipboard && navigator.clipboard.writeText) {
				try {
					navigator.clipboard.writeText(text).then(done, fallback);
				} catch (e) { fallback(); }
			} else { fallback(); }
		});
	});

	// Login 2FA: toggle the single second-factor field between authenticator
	// code (numeric, 6 digits) and backup/recovery code (alphanumeric). Same
	// field name ("totp") — the server accepts either, so no round trip needed.
	(function () {
		var toggle = document.querySelector("[data-2fa-toggle]");
		var input = document.querySelector("[data-2fa-input]");
		if (!toggle || !input) return;
		var label = document.querySelector("[data-2fa-label]");
		var hint = document.querySelector("[data-2fa-hint]");
		var recovery = false;
		var apply = function (refocus) {
			input.classList.remove("otp", "otp2");
			if (recovery) {
				input.classList.add("otp2");
				input.setAttribute("inputmode", "text");
				input.removeAttribute("pattern");
				input.removeAttribute("maxlength");
				input.placeholder = input.getAttribute("data-recovery-placeholder");
				if (label) label.textContent = "Backup‑Code";
				if (hint) hint.textContent = hint.getAttribute("data-recovery-hint");
				toggle.textContent = toggle.getAttribute("data-to-app");
			} else {
				input.classList.add("otp");
				input.setAttribute("inputmode", "numeric");
				input.setAttribute("pattern", "[0-9]*");
				input.setAttribute("maxlength", "6");
				input.placeholder = input.getAttribute("data-app-placeholder");
				if (label) label.textContent = "Zwei‑Faktor‑Code";
				if (hint) hint.textContent = hint.getAttribute("data-app-hint");
				toggle.textContent = toggle.getAttribute("data-to-recovery");
			}
			if (refocus) { input.value = ""; input.focus(); }
		};
		apply(false); // enhance the default (app) mode with numeric constraints
		toggle.addEventListener("click", function () { recovery = !recovery; apply(true); });
	})();

	// Sparkline value tooltip. Native <title> covers desktop hover; a tap (or
	// hover) on a point's hit column also shows a small positioned bubble so the
	// value is reachable on touch. element.style is CSSOM (allowed by the CSP).
	(function () {
		var hits = document.querySelectorAll(".spark__hit[data-tip]");
		if (!hits.length) return;
		var tip = null;
		var show = function (el) {
			var t = el.getAttribute("data-tip");
			if (!t) return;
			if (!tip) {
				tip = document.createElement("span");
				tip.className = "sparktip";
				document.body.appendChild(tip);
			}
			tip.textContent = t;
			var r = el.getBoundingClientRect();
			tip.style.left = (r.left + r.width / 2) + "px";
			tip.style.top = (r.top - 4) + "px";
			tip.classList.add("is-on");
		};
		var hide = function () { if (tip) tip.classList.remove("is-on"); };
		hits.forEach(function (el) {
			el.addEventListener("click", function (e) { e.stopPropagation(); show(el); });
			el.addEventListener("mouseenter", function () { show(el); });
			el.addEventListener("mouseleave", hide);
			el.addEventListener("focus", function () { show(el); });
			el.addEventListener("blur", hide);
		});
		document.addEventListener("click", hide);
	})();

	// Plain status toasts auto-hide after 4s. Errors and actionable feedback
	// (especially Undo) stay available until dismissal or navigation.
	// (Copying recovery codes is handled by the page-scoped recovery.js.)
	var flash = document.querySelector(".toast");
	if (flash) {
		var dismissToast = function () {
			flash.style.transition = "opacity .3s";
			flash.style.opacity = "0";
			setTimeout(function () { flash.remove(); }, 300);
		};
		var closeBtn = flash.querySelector("[data-toast-dismiss]");
		if (closeBtn) closeBtn.addEventListener("click", dismissToast);
		if (flash.getAttribute("role") !== "alert" && !flash.querySelector("form, a, button:not([data-toast-dismiss])")) {
			setTimeout(dismissToast, 4000);
		}
	}

	// Copy a companion input's value to the clipboard (e.g. the public Beleg link).
	document.querySelectorAll("[data-copy-src-btn]").forEach(function (btn) {
		btn.addEventListener("click", function () {
			var input = btn.parentElement.querySelector("[data-copy-src]");
			if (!input) return;
			input.select();
			var done = function () { var t = btn.textContent; btn.textContent = "Kopiert ✓"; setTimeout(function () { btn.textContent = t; }, 1500); };
			var legacy = function () { try { if (document.execCommand("copy")) done(); } catch (e) {} };
			if (navigator.clipboard) { navigator.clipboard.writeText(input.value).then(done).catch(legacy); }
			else { legacy(); }
		});
	});

	// Print trigger (CSP-safe replacement for an inline onclick handler).
	document.querySelectorAll("[data-print]").forEach(function (btn) {
		btn.addEventListener("click", function () { window.print(); });
	});

	/** Wires the side drawer's visibility, inert state and keyboard focus restoration when it exists. */
	(function () {
		var drawer = document.getElementById("drawer");
		if (!drawer) return;
		var scrim = document.querySelector(".drawer__scrim");
		var openers = document.querySelectorAll("[data-drawer-open]");
		var lastFocus = null;
		function setOpen(on) {
			if (on) lastFocus = document.activeElement;
			drawer.classList.toggle("is-open", on);
			drawer.setAttribute("aria-hidden", on ? "false" : "true");
			// inert keeps the closed (off-screen) drawer out of the tab order and
			// the accessibility tree — it is only hidden via CSS transform.
			if (on) { drawer.removeAttribute("inert"); } else { drawer.setAttribute("inert", ""); }
			if (scrim) scrim.hidden = !on;
			openers.forEach(function (b) { b.setAttribute("aria-expanded", on ? "true" : "false"); });
			// Move focus into the drawer on open, and restore it to the opener on
			// close, so keyboard/screen-reader users aren't stranded (a11y).
			if (on) {
				var first = dialogFocusables(drawer)[0];
				if (first) first.focus();
			} else if (lastFocus && typeof lastFocus.focus === "function") {
				lastFocus.focus();
				// Clear it so a later stray Escape (drawer already closed) can't yank
				// focus back to the opener from wherever the user has since moved.
				lastFocus = null;
			}
		}
		openers.forEach(function (b) { b.addEventListener("click", function () { setOpen(true); }); });
		document.querySelectorAll("[data-drawer-close]").forEach(function (b) {
			b.addEventListener("click", function () { setOpen(false); });
		});
		/** Handles Escape and focus wrapping only while the drawer is open. */
		document.addEventListener("keydown", function (e) {
			if (!drawer.classList.contains("is-open")) return;
			if (e.key === "Escape") { e.preventDefault(); setOpen(false); }
			else trapDialogFocus(drawer, e);
		});
	})();

	// Instant dark/light toggle: apply immediately, mirror to localStorage, and
	// persist the cookie in the background so server-rendered pages match.
	(function () {
		var toggles = document.querySelectorAll("[data-theme-toggle]");
		if (!toggles.length) return;
		toggles.forEach(function (btn) {
			btn.addEventListener("click", function (e) {
				e.preventDefault();
				var current = document.documentElement.getAttribute("data-theme");
				if (current !== "dark" && current !== "light") {
					current = window.matchMedia && window.matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light";
				}
				var next = current === "dark" ? "light" : "dark";
				document.documentElement.setAttribute("data-theme", next);
				try { localStorage.setItem("treckrr-theme", next); } catch (err) {}
				fetch("/theme?set=" + next, { credentials: "same-origin" }).catch(function () {});
			});
		});
	})();

	// ---- Beleg: print / copy-as-text / image export / Kostengrundlage ----
	(function () {
		var beleg = document.getElementById("beleg");
		if (!beleg) return;
		var scope = beleg.parentNode;

		function toast(msg) {
			var t = document.createElement("div");
			t.className = "beleg-toast";
			t.setAttribute("role", "status");
			t.textContent = msg;
			document.body.appendChild(t);
			requestAnimationFrame(function () { t.classList.add("is-on"); });
			setTimeout(function () {
				t.classList.remove("is-on");
				setTimeout(function () { t.remove(); }, 260);
			}, 1900);
		}
		function txt(el, sel) {
			var n = el.querySelector(sel);
			if (n && sel === ".beleg__t") {
				return Array.from(n.childNodes).map(function (part) {
					return part.textContent.replace(/\s+/g, " ").trim();
				}).filter(Boolean).join(" · ");
			}
			return n ? n.textContent.replace(/\s+/g, " ").trim() : "";
		}

		// Clean, label-based plain-text version of the currently shown beleg.
		function belegText() {
			if (beleg.classList.contains("beleg--document")) {
				var sections = [];
				var header = beleg.querySelector(".beleg__invoice");
				if (header) sections.push(header.innerText.trim());
				beleg.querySelectorAll("table").forEach(function (table) {
					sections.push(Array.from(table.rows).map(function (row) {
						return Array.from(row.cells).map(function (cell) { return cell.innerText.trim(); }).join(" | ");
					}).join("\n"));
				});
				beleg.querySelectorAll(":scope > p, .beleg__payinfo-txt > span, .beleg__payinfo-txt > strong").forEach(function (el) {
					if (!el.closest(".no-print")) sections.push(el.innerText.trim());
				});
				return sections.join("\n\n");
			}
			var out = [];
			Array.prototype.forEach.call(beleg.children, function (el) {
				if (el.classList.contains("beleg__hero")) {
					out.push("Beleg · " + txt(el, ".beleg__who") + " · " + txt(el, ".beleg__yr"));
					out.push((txt(el, ".beleg__hl") || "Saldo") + ": " + txt(el, ".beleg__hv"));
					var hb = el.querySelector(".beleg__hb");
					if (hb) out.push(hb.textContent.replace(/\s+/g, " ").trim());
					out.push("--------------------------------");
				} else if (el.classList.contains("beleg__sec")) {
					out.push(el.textContent.trim() + ":");
				} else if (el.classList.contains("beleg__items")) {
					// Itemized Leistungen (grouped by day). Carry the day's date onto
					// its continuation rows, whose date cell is blank in the markup.
					if (beleg.classList.contains("beleg--bundle")) return;
					var lastDate = "";
					Array.prototype.forEach.call(el.children, function (c) {
						if (c.classList.contains("beleg__empty")) { out.push("  " + c.textContent.trim()); return; }
						if (!c.classList.contains("beleg__lrow")) return;
						var d = txt(c, ".beleg__d"), t = txt(c, ".beleg__t"),
							h = txt(c, ".beleg__h"), b = txt(c, ".beleg__b");
						if (d) { lastDate = d; } else { d = lastDate; }
						var line = "  " + d + " · " + t;
						if (h && h !== "—") line += " · " + h + " h";
						out.push(line + " · " + b);
					});
				} else if (el.classList.contains("beleg__bundle")) {
					// Aggregated Leistungen — only when the "Bündeln" view is active.
					if (!beleg.classList.contains("beleg--bundle")) return;
					Array.prototype.forEach.call(el.children, function (c) {
						if (!c.classList.contains("beleg__brow")) return;
						var t = txt(c, ".beleg__t"), h = txt(c, ".beleg__h"), b = txt(c, ".beleg__b");
						out.push("  " + t + (h ? " · " + h + " h" : "") + " · " + b);
					});
				} else if (el.classList.contains("beleg__lrow")) {
					// Verrechnung rows (direct children of the beleg).
					var d = txt(el, ".beleg__d"), t = txt(el, ".beleg__t"),
						h = txt(el, ".beleg__h"), b = txt(el, ".beleg__b");
					var line = "  " + d + " · " + t;
					if (h && h !== "—") line += " · " + h + " h";
					out.push(line + " · " + b);
				} else if (el.classList.contains("beleg__lsub")) {
					var c = el.children;
					var lbl = c[1] ? c[1].textContent.trim() : "";
					var hh = c[2] ? c[2].textContent.trim() : "";
					var bb = c[3] ? c[3].textContent.trim() : "";
					out.push("  " + lbl + ": " + (hh ? hh + " · " : "") + bb);
				} else if (el.classList.contains("beleg__grund")) {
					if (!beleg.classList.contains("beleg--grund")) return;
					out.push("");
					out.push(txt(el, ".beleg__grund-h"));
					Array.prototype.forEach.call(el.children, function (c) {
						var sp = c.querySelectorAll("span");
						if (c.classList.contains("beleg__gt--head") || c.classList.contains("beleg__gm--head")) {
							// The head row's bold entity word doubles as the section label.
							var cap = c.querySelector(".beleg__ghcap");
							if (cap) out.push(cap.textContent.trim() + ":");
						} else if (c.classList.contains("beleg__grund-h") || c.classList.contains("beleg__grund-sub")) {
							/* skip section header/sub */
						} else if (c.classList.contains("beleg__gt")) {
							var idEl = c.querySelector(".beleg__gt-id");
							if (idEl) {
								var psSmall = idEl.querySelector("small");
								var psTxt = psSmall ? psSmall.textContent.trim() : "";
								var idMain = idEl.textContent.replace(psTxt, "").replace(/\s+/g, " ").trim();
								if (idMain) out.push("  " + idMain + (psTxt ? " · " + psTxt : ""));
							}
							var blEl = c.querySelector(".beleg__gt-bl");
							var smEl = blEl ? blEl.querySelector("small") : null;
							var mach = smEl ? smEl.textContent.trim() : "";
							var bl = blEl ? blEl.textContent.replace(mach, "").replace(/\s+/g, " ").trim() : "";
							out.push("    " + bl + " · " + txt(c, ".beleg__gt-ps") + " €/PS·h · " + txt(c, ".beleg__gt-rt") + "/h" + (mach ? "  → " + mach : ""));
						} else if (c.classList.contains("beleg__gm")) {
							out.push("  " + sp[0].textContent.trim() + " · " + sp[1].textContent.trim() + " AB · " + sp[2].textContent.trim() + " €/AB·h · " + sp[3].textContent.trim() + "/h");
						}
					});
				} else if (el.classList.contains("beleg__foot")) {
					out.push("");
					out.push(el.textContent.trim());
				}
			});
			return out.join("\n");
		}
		function copyText(s) {
			if (navigator.clipboard && navigator.clipboard.writeText) {
				return navigator.clipboard.writeText(s);
			}
			return new Promise(function (res, rej) {
				var a = document.createElement("textarea");
				a.value = s; a.style.position = "fixed"; a.style.opacity = "0";
				document.body.appendChild(a); a.select();
				var ok = false;
				try { ok = document.execCommand("copy"); } catch (e) { ok = false; }
				a.remove();
				if (ok) { res(); } else { rej(new Error("copy failed")); }
			});
		}

		// Image export: clone with inlined computed styles + inlined fonts,
		// rasterize via an SVG foreignObject → canvas → PNG. No external libs.
		function b64(buf) {
			var bytes = new Uint8Array(buf), s = "", chunk = 0x8000;
			for (var i = 0; i < bytes.length; i += chunk) {
				s += String.fromCharCode.apply(null, bytes.subarray(i, i + chunk));
			}
			return btoa(s);
		}
		function inlineFonts() {
			// Werkblatt: Manrope is retired — headings render in JetBrains Mono,
			// so the export inlines only the faces the page actually uses.
			var faces = [
				["Hanken Grotesk", "400 700", "/static/fonts/hanken-400.woff2"],
				["JetBrains Mono", "500 700", "/static/fonts/jetbrainsmono-500.woff2"]
			];
			return Promise.all(faces.map(function (f) {
				return fetch(f[2]).then(function (r) {
					if (!r.ok) throw new Error("font " + r.status);
					return r.arrayBuffer();
				}).then(function (buf) {
					return '@font-face{font-family:"' + f[0] + '";font-weight:' + f[1]
						+ ';src:url(data:font/woff2;base64,' + b64(buf) + ') format("woff2")}';
				}).catch(function () { return ""; });
			})).then(function (parts) { return parts.join(""); });
		}
		function inlineStyles(src, dst) {
			var cs = getComputedStyle(src), s = "";
			for (var i = 0; i < cs.length; i++) {
				var p = cs[i]; s += p + ":" + cs.getPropertyValue(p) + ";";
			}
			// cssText, not setAttribute("style", …): the latter writes a style
			// ATTRIBUTE, which style-src 'self' blocks, so every element in the clone
			// came out unstyled and the exported PNG lost its layout. Assigning through
			// the CSSOM is not governed by CSP and applies normally.
			dst.style.cssText = s;
			var sc = src.children, dc = dst.children;
			for (var j = 0; j < sc.length; j++) inlineStyles(sc[j], dc[j]);
		}
		/** Renders the full-width document, without screen-only scroll tools, and resolves to a 2x PNG blob. */
		function belegPng() {
			var rect = beleg.getBoundingClientRect();
			// Use the full CONTENT size, not the viewport-constrained box: on a narrow
			// screen the beleg's rows/summary line can be wider than what's visible, and
			// sizing the canvas to rect.width alone clips everything on the right.
			var w = Math.ceil(Math.max(rect.width, beleg.scrollWidth));
			beleg.querySelectorAll(".tablewrap").forEach(function (region) {
				w = Math.max(w, region.scrollWidth + 32);
			});
			// Measure the height AND capture the computed styles at the SAME width the
			// clone will render at: forcing a wider width reflows the content (grid
			// tracks, wrap points, height), so both must be read while the widened layout
			// is applied. Briefly apply the width, then clone + inline styles + measure
			// inside that window; try/finally guarantees the live element is restored even
			// if cloning throws.
			var prevW = beleg.style.width, prevMax = beleg.style.maxWidth, prevOv = beleg.style.overflow;
			var scrollTools = Array.from(beleg.querySelectorAll(".table-scroll-tools"));
			var toolVisibility = scrollTools.map(function (tool) { return tool.hidden; });
			var h, clone;
			try {
				// Navigation affordances belong to the screen, not the exported document.
				scrollTools.forEach(function (tool) { tool.hidden = true; });
				beleg.style.maxWidth = "none"; beleg.style.overflow = "visible"; beleg.style.width = w + "px";
				h = Math.ceil(beleg.scrollHeight);
				clone = beleg.cloneNode(true);
				inlineStyles(beleg, clone);
			} finally {
				beleg.style.width = prevW; beleg.style.maxWidth = prevMax; beleg.style.overflow = prevOv;
				scrollTools.forEach(function (tool, i) { tool.hidden = toolVisibility[i]; });
			}
			clone.querySelectorAll(".table-scroll-tools").forEach(function (tool) { tool.remove(); });
			// The live .beleg clips with overflow:hidden and is capped by max-width; in the
			// foreignObject those would shave the right edge off. Let the clone size to the
			// full captured width and show everything so no column is cut.
			// Each override sets the LOGICAL twin alongside the physical name.
			// getComputedStyle enumerates both and inlineStyles copies the lot in that
			// order, so whichever lands later in the declaration wins — inline-size sits
			// after width, and margin-inline after margin. Zeroing only marginLeft and
			// marginRight therefore left the beleg's centring margin (210px at this
			// width) in force: the clone rendered that far to the right and carried its
			// right-hand column off the canvas.
			clone.style.setProperty("overflow", "visible");
			["max-width", "max-inline-size"].forEach(function (k) { clone.style.setProperty(k, "none"); });
			["width", "inline-size"].forEach(function (k) { clone.style.setProperty(k, w + "px"); });
			["margin-left", "margin-right", "margin-inline"].forEach(function (k) { clone.style.setProperty(k, "0"); });
			clone.querySelectorAll(".tablewrap").forEach(function (region) {
				region.style.width = "100%"; region.style.maxWidth = "none"; region.style.overflow = "visible";
			});
			var images = Array.from(clone.querySelectorAll("img")).map(function (picture) {
				var src = new URL(picture.getAttribute("src"), window.location.href);
				if (src.origin !== window.location.origin) return Promise.reject(new Error("non-local image"));
				return fetch(src.href, { credentials: "same-origin" }).then(function (response) {
					var mediaType = (response.headers.get("Content-Type") || "").split(";", 1)[0].trim().toLowerCase();
					if (!response.ok || mediaType !== "image/png") throw new Error("image export failed");
					return response.arrayBuffer();
				}).then(function (buffer) { picture.setAttribute("src", "data:image/png;base64," + b64(buffer)); });
			});
			return Promise.all([inlineFonts(), Promise.all(images)]).then(function (assets) {
				var fontCss = assets[0];
				var xml = new XMLSerializer().serializeToString(clone);
				var svg = '<svg xmlns="http://www.w3.org/2000/svg" width="' + w + '" height="' + h + '">'
					+ '<foreignObject width="100%" height="100%">'
					+ '<div xmlns="http://www.w3.org/1999/xhtml" style="width:' + w + 'px">'
					+ '<style>' + fontCss + '</style>' + xml + '</div></foreignObject></svg>';
				var url = "data:image/svg+xml;charset=utf-8," + encodeURIComponent(svg);
				return new Promise(function (res, rej) {
					var img = new Image();
					img.onload = function () {
						var scale = 2, cv = document.createElement("canvas");
						cv.width = w * scale; cv.height = h * scale;
						var ctx = cv.getContext("2d");
						ctx.scale(scale, scale);
						// Ground for the exported PNG. On authenticated pages the backdrop
						// canvas owns the ground and body is transparent (.has-appbg in
						// app.css), so fall through to <html>, which still carries --bg —
						// otherwise a Nachtschicht Beleg would export on white. Plain
						// white stays the last resort.
						var opaqueBg = function (c) { return c && c !== "transparent" && !/rgba?\(\s*0\s*,\s*0\s*,\s*0\s*,\s*0\s*\)/.test(c); };
						var bg = getComputedStyle(document.body).backgroundColor;
						if (!opaqueBg(bg)) bg = getComputedStyle(document.documentElement).backgroundColor;
						if (!opaqueBg(bg)) bg = "#fff";
						ctx.fillStyle = bg;
						ctx.fillRect(0, 0, w, h);
						ctx.drawImage(img, 0, 0);
						cv.toBlob(function (blob) { if (blob) { res(blob); } else { rej(new Error("toBlob null")); } }, "image/png");
					};
					img.onerror = function () { rej(new Error("svg load failed")); };
					img.src = url;
				});
			});
		}
		function download(blob, name) {
			var u = URL.createObjectURL(blob), a = document.createElement("a");
			a.href = u; a.download = name; document.body.appendChild(a); a.click();
			a.remove(); setTimeout(function () { URL.revokeObjectURL(u); }, 1000);
		}

		var printBtn = scope.querySelector("[data-beleg-print]");
		if (printBtn) printBtn.addEventListener("click", function () { window.print(); });

		var copyBtn = scope.querySelector("[data-beleg-copy]");
		if (copyBtn) copyBtn.addEventListener("click", function () {
			copyText(belegText()).then(
				function () { toast("Beleg als Text kopiert"); },
				function () { toast("Kopieren war nicht möglich"); });
		});

		var grundBtn = scope.querySelector("[data-beleg-grund]");
		if (grundBtn) grundBtn.addEventListener("click", function () {
			var on = !beleg.classList.contains("beleg--grund");
			beleg.classList.toggle("beleg--grund", on);
			grundBtn.setAttribute("aria-pressed", on ? "true" : "false");
		});

		var rechnungBtn = scope.querySelector("[data-beleg-rechnung]");
		if (rechnungBtn) rechnungBtn.addEventListener("click", function () {
			var on = !beleg.classList.contains("beleg--rechnung");
			beleg.classList.toggle("beleg--rechnung", on);
			rechnungBtn.setAttribute("aria-pressed", on ? "true" : "false");
		});

		var calculationBtn = scope.querySelector("[data-beleg-calculation]");
		if (calculationBtn) {
			scope.classList.add("is-calculation-collapsible");
			calculationBtn.addEventListener("click", function () {
				var on = !beleg.classList.contains("beleg--calculation");
				beleg.classList.toggle("beleg--calculation", on);
				calculationBtn.setAttribute("aria-pressed", on ? "true" : "false");
			});
		}

		var bundleBtn = scope.querySelector("[data-beleg-bundle]");
		if (bundleBtn) bundleBtn.addEventListener("click", function () {
			var on = !beleg.classList.contains("beleg--bundle");
			beleg.classList.toggle("beleg--bundle", on);
			bundleBtn.setAttribute("aria-pressed", on ? "true" : "false");
		});

		var imgBtn = scope.querySelector("[data-beleg-image]");
		if (imgBtn) imgBtn.addEventListener("click", function () {
			if (imgBtn.disabled) return;
			imgBtn.disabled = true;
			belegPng().then(function (blob) {
				var canClip = window.ClipboardItem && navigator.clipboard && navigator.clipboard.write;
				if (canClip) {
					return navigator.clipboard.write([new ClipboardItem({ "image/png": blob })]).then(
						function () { toast("Beleg als Bild kopiert"); },
						function () { download(blob, "beleg.png"); toast("Beleg als Bild gespeichert"); });
				}
				download(blob, "beleg.png"); toast("Beleg als Bild gespeichert");
			}).catch(function () {
				toast("Bild-Export hier nicht möglich – nutze Drucken/PDF");
			}).then(function () { imgBtn.disabled = false; });
		});

		// Share the Beleg as a PNG via the native share sheet (WhatsApp/Signal/…),
		// falling back to a download where file-sharing isn't supported.
		var shareBtn = scope.querySelector("[data-beleg-share]");
		if (shareBtn) shareBtn.addEventListener("click", function () {
			if (shareBtn.disabled) return;
			shareBtn.disabled = true;
			var name = (beleg.getAttribute("data-beleg-name") || "beleg") + ".png";
			belegPng().then(function (blob) {
				var file = new File([blob], name, { type: "image/png" });
				if (navigator.canShare && navigator.canShare({ files: [file] })) {
					return navigator.share({ files: [file], title: "Beleg" }).catch(function (e) {
						if (e && e.name === "AbortError") return; // user cancelled
						download(blob, name); toast("Beleg gespeichert");
					});
				}
				download(blob, name); toast("Teilen hier nicht möglich – Beleg gespeichert");
			}).catch(function () {
				toast("Bild-Export hier nicht möglich – nutze Drucken/PDF");
			}).then(function () { shareBtn.disabled = false; });
		});
	})();

	// Register the service worker for offline/PWA support.
	if ("serviceWorker" in navigator) {
		window.addEventListener("load", function () {
			navigator.serviceWorker.register("/sw.js").catch(function () { /* ignore */ });
		});
	}

	/** Enhances backup schedule fields with friendly modes and a client-side preview of upcoming runs. */
	(function () {
		var cols = document.querySelectorAll("[data-sched-col]");
		if (!cols.length) return;
		var DOW = ["Sonntag", "Montag", "Dienstag", "Mittwoch", "Donnerstag", "Freitag", "Samstag"];
		function pad(n) { return String(n).padStart(2, "0"); }
		function num(s) { return /^\d+$/.test(s); }
		function describe(expr) {
			expr = (expr || "").trim();
			if (!expr) return { ok: true, t: "Ausgeschaltet (kein Zeitplan)." };
			var p = expr.split(/\s+/);
			if (p.length !== 5) return { ok: false, t: "Ungültig: erwartet 5 Felder (Minute Stunde Tag Monat Wochentag)." };
			var mi = p[0], ho = p[1], dom = p[2], mon = p[3], dow = p[4], m;
			var star = dom === "*" && mon === "*" && dow === "*";
			if ((m = mi.match(/^\*\/(\d+)$/)) && ho === "*" && star) return { ok: true, t: "Alle " + m[1] + " Minuten." };
			if (mi === "0" && ho === "*" && star) return { ok: true, t: "Stündlich (zur vollen Stunde)." };
			if ((m = ho.match(/^\*\/(\d+)$/)) && num(mi) && star) return { ok: true, t: "Alle " + m[1] + " Stunden (um Minute " + mi + ")." };
			if (num(mi) && num(ho) && mon === "*") {
				var time = pad(ho) + ":" + pad(mi) + " Uhr";
				if (dom === "*" && dow === "*") return { ok: true, t: "Täglich um " + time + "." };
				if (dom === "*" && num(dow)) return { ok: true, t: "Jeden " + DOW[parseInt(dow, 10) % 7] + " um " + time + "." };
				if (dom !== "*" && dow === "*") return { ok: true, t: "Monatlich am " + dom + ". um " + time + "." };
			}
			return { ok: true, t: "Cron: " + expr + " (Standardausdruck)." };
		}
		function match(f, v) {
			if (f === "*") return true;
			return f.split(",").some(function (part) {
				var mm = part.match(/^\*\/(\d+)$/);
				if (mm) return v % parseInt(mm[1], 10) === 0;
				return /^\d+$/.test(part) && parseInt(part, 10) === v;
			});
		}
		function nextRuns(expr, k) {
			expr = (expr || "").trim();
			var out = [];
			if (!expr) return out;
			var p = expr.split(/\s+/);
			if (p.length !== 5) return out;
			var t = new Date(Date.now() + 60000); t.setSeconds(0, 0);
			for (var i = 0; i < 60 * 24 * 60 && out.length < k; i++) {
				var d = t.getDay();
				if (match(p[0], t.getMinutes()) && match(p[1], t.getHours()) && match(p[2], t.getDate()) &&
					match(p[3], t.getMonth() + 1) && (p[4] === "*" || match(p[4], d) || (d === 0 && match(p[4], 7)))) out.push(new Date(t));
				t = new Date(t.getTime() + 60000);
			}
			return out;
		}
		var fmtChip = function (d) { return d.toLocaleString("de-DE", { weekday: "short", hour: "2-digit", minute: "2-digit" }); };
		var fmtNext = function (d) { return d.toLocaleString("de-DE", { day: "2-digit", month: "2-digit", year: "numeric", hour: "2-digit", minute: "2-digit" }); };

		// Detect which friendly mode best represents a cron expression.
		function detectMode(expr) {
			var p = (expr || "").trim().split(/\s+/);
			if (p.length !== 5) return { mode: "cron" };
			var mi = p[0], ho = p[1], dom = p[2], mon = p[3], dow = p[4];
			if (num(mi) && num(ho) && mon === "*" && dom === "*" && dow === "*")
				return { mode: "daily", time: pad(ho) + ":" + pad(mi) };
			if (num(mi) && num(ho) && mon === "*" && dom === "*" && num(dow))
				return { mode: "weekly", time: pad(ho) + ":" + pad(mi), dow: dow };
			var m = ho.match(/^\*\/(\d+)$/);
			if (mi === "0" && m && dom === "*" && mon === "*" && dow === "*")
				return { mode: "hours", n: m[1] };
			return { mode: "cron" };
		}
		/** Builds labeled schedule controls from preset/numeric values; raw cron mode needs no extra rows. */
		function buildRows(mode, init) {
			if (mode === "daily") return '<div class="bkp__arow">um <input type="time" data-k="time" aria-label="Uhrzeit" value="' + (init.time || "03:00") + '"> Uhr</div>';
			if (mode === "hours") return '<div class="bkp__arow">alle <input class="input input--num" data-k="n" aria-label="Intervall in Stunden" type="number" min="1" value="' + (init.n || 6) + '"> Stunden</div>';
			if (mode === "weekly") return '<div class="bkp__arow">jeden <select class="input" data-k="dow" aria-label="Wochentag">' +
				[1, 2, 3, 4, 5, 6, 0].map(function (i) { return '<option value="' + i + '">' + DOW[i] + '</option>'; }).join("") +
				'</select> um <input type="time" data-k="time" aria-label="Uhrzeit" value="' + (init.time || "03:00") + '"></div>';
			return ""; // cron mode: the raw input is shown instead
		}
		function cronFrom(col, mode) {
			var g = function (k) { return col.querySelector('[data-k="' + k + '"]'); };
			if (mode === "daily") { var t = (g("time").value || "03:00").split(":"); return (+t[1]) + " " + (+t[0]) + " * * *"; }
			if (mode === "hours") { return "0 */" + (g("n").value || 6) + " * * *"; }
			if (mode === "weekly") { var w = (g("time").value || "03:00").split(":"); return (+w[1]) + " " + (+w[0]) + " * * " + g("dow").value; }
			return col.querySelector(".bkp__cron-input").value;
		}

		Array.prototype.forEach.call(cols, function (col) {
			var seg = col.querySelector("[data-cron-modes]");
			var rows = col.querySelector(".bkp__cron-rows");
			var cronInput = col.querySelector(".bkp__cron-input");
			var cronLabel = col.querySelector(".bkp__cron-label");
			var desc = col.querySelector(".bkp__desc");
			var tlbl = col.querySelector(".bkp__tlbl");
			var timeline = col.querySelector(".bkp__timeline");
			var next = col.querySelector(".bkp__next");
			var init = { time: col.getAttribute("data-default-time") || "03:00", dow: col.getAttribute("data-default-dow") || "1" };
			var mode = "cron";

			function refresh() {
				var c = cronFrom(col, mode);
				cronInput.value = c; // canonical field that submits
				var r = describe(c);
				desc.textContent = r.t;
				desc.classList.toggle("bkp__desc--bad", !r.ok);
				var runs = r.ok ? nextRuns(c, 3) : [];
				tlbl.hidden = runs.length === 0;
				timeline.innerHTML = runs.map(function (d) { return '<span class="bkp__tl">' + fmtChip(d) + "</span>"; }).join("");
				next.innerHTML = "nächste Ausführung: <strong>" + (runs.length ? fmtNext(runs[0]) : "—") + "</strong>";
			}
			function render() {
				Array.prototype.forEach.call(seg.querySelectorAll("button"), function (b) { b.classList.toggle("on", b.getAttribute("data-m") === mode); });
				rows.innerHTML = buildRows(mode, init);
				var showCron = mode === "cron";
				cronInput.classList.toggle("bkp__hide", !showCron);
				if (cronLabel) cronLabel.classList.toggle("bkp__hide", !showCron);
				rows.querySelectorAll("input,select").forEach(function (el) { el.addEventListener("input", refresh); });
				if (mode === "weekly") { var s = rows.querySelector('[data-k="dow"]'); if (s) s.value = init.dow; }
				refresh();
			}

			var auto = col.querySelector("[data-auto]");
			seg.hidden = false;
			cronInput.addEventListener("input", function () { if (mode === "cron") refresh(); });
			Array.prototype.forEach.call(seg.querySelectorAll("button"), function (b) {
				b.addEventListener("click", function () { mode = b.getAttribute("data-m"); render(); });
			});

			// "Automatisch" toggles the whole destination on/off: unchecked writes an
			// empty cron (= off); checked seeds a sensible default the first time.
			function applyAuto(on, seed) {
				col.classList.toggle("bkp__off", !on);
				if (!on) {
					cronInput.value = "";
					desc.textContent = "Ausgeschaltet (kein Zeitplan).";
					desc.classList.remove("bkp__desc--bad");
					return;
				}
				if (seed && !cronInput.value.trim()) {
					var t = (init.time || "03:00").split(":");
					mode = "daily";
					cronInput.value = (+t[1]) + " " + (+t[0]) + " * * *";
				}
				var d = detectMode(cronInput.value);
				mode = d.mode;
				if (d.time) init.time = d.time;
				if (d.dow) init.dow = d.dow;
				if (d.n) init.n = d.n;
				render();
			}

			if (auto) {
				auto.checked = cronInput.value.trim() !== "";
				applyAuto(auto.checked, false);
				auto.addEventListener("change", function () { applyAuto(auto.checked, true); });
			} else {
				var det = detectMode(cronInput.value);
				mode = det.mode;
				if (det.time) init.time = det.time;
				if (det.dow) init.dow = det.dow;
				if (det.n) init.n = det.n;
				render();
			}
		});
	})();

	// ---- Backup restore: validate via fetch so the file/key survive ---------
	(function () {
		var form = document.querySelector("[data-restore-form]");
		if (!form) return;
		var btn = form.querySelector("[data-validate-btn]");
		var out = form.querySelector("[data-validate-result]");
		if (!btn || !out) return;
		btn.addEventListener("click", function (e) {
			e.preventDefault();
			if (!form.reportValidity()) return; // require file + key
			btn.disabled = true;
			out.hidden = false;
			out.classList.remove("bkp__desc--bad");
			out.textContent = "Prüfe …";
			fetch("/admin/backup/validate", {
				method: "POST",
				body: new FormData(form),
				headers: { "Accept": "application/json" },
				credentials: "same-origin",
			}).then(function (r) {
				if (r.status === 413) { throw new Error("Datei zu groß."); }
				if (!r.ok) { throw new Error("Validierung fehlgeschlagen (Status " + r.status + ")."); }
				return r.json();
			})
				.then(function (d) {
					out.textContent = d.message || (d.ok ? "Gültig." : "Fehler.");
					out.classList.toggle("bkp__desc--bad", !d.ok);
				})
				.catch(function (err) {
					out.textContent = (err && err.message) || "Validierung fehlgeschlagen.";
					out.classList.add("bkp__desc--bad");
				})
				.then(function () { btn.disabled = false; });
		});
	})();

	function modalOpen() {
		return !!document.querySelector('dialog[open], [role="dialog"][aria-modal="true"]:not([hidden]):not([aria-hidden="true"])');
	}

	/** Wires Ctrl/Cmd+K search with local navigation, debounced /api/search results and keyboard selection. */
	(function () {
		var ov = null, input = null, list = null, items = [], sel = -1, timer = null, seq = 0, lastFocus = null;
		// Werkblatt F4: stamped mono type plates per result kind instead of emoji —
		// the palette speaks the same machine-ledger voice as the rest of the app.
		var ICON = { neighbor: "NB", invoice: "RE", base: "GL", tractor: "TR", machine: "MA", load: "ST", gespann: "GE", nav: "NAV" };

		// Static navigation targets: category/section names ("Grundlagen", "Jahre") are
		// not data rows, so they can't come from /api/search — offer them as jump
		// destinations, matched on their label + keywords (accent-folded).
		var COMMANDS = [
			{ label: "Übersicht", sub: "Dashboard", url: "/", kw: "start home dashboard uebersicht" },
			{ label: "Nachbarn", sub: "verwalten", url: "/neighbors", kw: "nachbar kontakte" },
			{ label: "Grundlagen", sub: "Traktoren · Maschinen · Belastungsstufen · Preise", url: "/bases", kw: "grundlagen bemessung preise preisliste traktoren maschinen belastungsstufen laststufen gespanne" },
			{ label: "Jahre", sub: "Abrechnungsjahre", url: "/years", kw: "jahr abrechnung" },
			{ label: "Mahnwesen", sub: "Offene Posten", url: "/mahnwesen", kw: "mahnung offen faellig zahlung" },
			{ label: "Hilfe & Begriffe", sub: "Glossar", url: "/hilfe", kw: "hilfe glossar begriffe erklaerung bemessungsgrundlage belastungsstufe gespann gegenleistung verrechnung guthaben festschreibung storno gutschrift zwischenstand neuberechnung" }
		];
		function fold(x) { return x.toLowerCase().normalize("NFKD").replace(/[̀-ͯ]/g, ""); }
		function localCommands(q) {
			var f = fold(q);
			return COMMANDS.filter(function (c) { return fold(c.label + " " + c.kw).indexOf(f) !== -1; })
				.map(function (c) { return { kind: "nav", label: c.label, sub: c.sub, url: c.url }; });
		}
		/**
		 * Closes the palette, restores focus and invalidates in-flight search results so
		 * reopening cannot select an unseen result from the previous search.
		 */
		function close() {
			if (!ov) return;
			ov.remove(); ov = null; items = []; sel = -1; seq++;
			if (lastFocus && typeof lastFocus.focus === "function") lastFocus.focus();
			lastFocus = null;
		}
		/** Creates and focuses the search dialog once, preserving the opener for close-time focus restoration. */
		function open() {
			if (ov) return;
			lastFocus = document.activeElement;
			ov = document.createElement("div"); ov.className = "cmdk"; ov.setAttribute("role", "dialog");
			ov.setAttribute("aria-modal", "true");
			ov.setAttribute("aria-label", "Suche");
			var box = document.createElement("div"); box.className = "cmdk__box";
			input = document.createElement("input"); input.className = "cmdk__input input";
			input.type = "search"; input.placeholder = "Suchen: Nachbar, Rechnung, Traktor, Grundlagen …";
			input.setAttribute("aria-label", "Suche"); input.setAttribute("role", "combobox");
			input.setAttribute("aria-autocomplete", "list"); input.setAttribute("aria-controls", "cmdk-list");
			input.setAttribute("aria-expanded", "true"); input.autocomplete = "off";
			list = document.createElement("ul"); list.className = "cmdk__list"; list.id = "cmdk-list";
			list.setAttribute("role", "listbox");
			box.appendChild(input); box.appendChild(list); ov.appendChild(box);
			ov.addEventListener("mousedown", function (e) { if (e.target === ov) close(); });
			ov.addEventListener("keydown", function (e) { trapDialogFocus(ov, e); });
			input.addEventListener("input", function () { query(input.value); });
			input.addEventListener("keydown", onKey);
			document.body.appendChild(ov); input.focus();
		}
		/** Replaces palette results using text nodes and synchronizes the initial selection's ARIA state. */
		function render(res) {
			items = res; sel = res.length ? 0 : -1; list.textContent = "";
			/** Builds one selectable result without interpreting its label or subtitle as HTML. */
			res.forEach(function (r, i) {
				var li = document.createElement("li");
				li.className = "cmdk__item" + (i === sel ? " is-sel" : "");
				li.id = "cmdk-opt-" + i; li.setAttribute("role", "option");
				li.setAttribute("aria-selected", i === sel ? "true" : "false");
				var ic = document.createElement("span");
				ic.className = "cmdk__ic" + (r.kind === "nav" ? " cmdk__ic--nav" : "");
				ic.textContent = ICON[r.kind] || "··";
				var tx = document.createElement("span"); tx.className = "cmdk__tx";
				var lb = document.createElement("span"); lb.className = "cmdk__lb"; lb.textContent = r.label;
				tx.appendChild(lb);
				if (r.sub) { var sb = document.createElement("span"); sb.className = "cmdk__sub"; sb.textContent = r.sub; tx.appendChild(sb); }
				li.appendChild(ic); li.appendChild(tx);
				li.addEventListener("mousedown", function (e) { e.preventDefault(); go(i); });
				list.appendChild(li);
			});
			if (sel >= 0) input.setAttribute("aria-activedescendant", "cmdk-opt-" + sel);
			else input.removeAttribute("aria-activedescendant");
		}
		/** Keeps visual selection, screen-reader active descendant and scrolling aligned with the selected index. */
		function highlight() {
			Array.prototype.forEach.call(list.children, function (li, i) {
				li.classList.toggle("is-sel", i === sel);
				li.setAttribute("aria-selected", i === sel ? "true" : "false");
			});
			if (sel >= 0) {
				input.setAttribute("aria-activedescendant", "cmdk-opt-" + sel);
				var active = list.children[sel];
				if (active && active.scrollIntoView) active.scrollIntoView({ block: "nearest" });
			}
		}
		function go(i) { var r = items[i]; if (r && r.url) window.location.href = r.url; }
		function query(q) {
			clearTimeout(timer);
			var t = q.trim();
			// seq++ so a fetch already in flight from a longer query can't repaint stale
			// hits once the input narrows below the 2-char threshold.
			if (t.length < 2) { seq++; render([]); return; }
			// Show matching nav targets instantly; append the debounced API data hits.
			var local = localCommands(t);
			render(local);
			var mine = ++seq;
			timer = setTimeout(function () {
				fetch("/api/search?q=" + encodeURIComponent(t), { credentials: "same-origin" })
					.then(function (r) { return r.ok ? r.json() : []; })
					.then(function (res) { if (mine === seq) render(local.concat(res || [])); })
					.catch(function () { if (mine === seq) render(local); });
			}, 180);
		}
		function onKey(e) {
			if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); close(); }
			else if (e.key === "ArrowDown") { e.preventDefault(); if (items.length) { sel = (sel + 1) % items.length; highlight(); } }
			else if (e.key === "ArrowUp") { e.preventDefault(); if (items.length) { sel = (sel - 1 + items.length) % items.length; highlight(); } }
			else if (e.key === "Enter") { e.preventDefault(); if (sel >= 0) go(sel); }
		}
		document.querySelectorAll("[data-cmdk-open]").forEach(function (btn) {
			btn.addEventListener("click", function () { if (ov) close(); else open(); });
		});
		document.addEventListener("keydown", function (e) {
			if ((e.ctrlKey || e.metaKey) && (e.key === "k" || e.key === "K") && (ov || !modalOpen())) { e.preventDefault(); if (ov) close(); else open(); }
		});
	})();

	/** Keeps the compact mobile year selector equivalent to the desktop year links. */
	document.querySelectorAll("[data-year-select]").forEach(function (select) {
		select.addEventListener("change", function () {
			if (select.form) select.form.requestSubmit();
		});
	});

	// Make horizontal overflow discoverable without adding controls to tables that fit.
	(function () {
		var refreshers = [];
		document.querySelectorAll(".tablewrap").forEach(function (region, index) {
			var table = region.querySelector("table");
			if (!table) return;
			if (!region.id) {
				var id = "scroll-table-" + index;
				while (document.getElementById(id)) id += "-next";
				region.id = id;
			}
			var authoredTabIndex = region.hasAttribute("tabindex");
			if (!region.hasAttribute("role")) region.setAttribute("role", "region");
			if (!region.hasAttribute("aria-label") && !region.hasAttribute("aria-labelledby")) {
				region.setAttribute("aria-label", table.caption ? table.caption.textContent.trim() : "Datentabelle " + (index + 1));
			}
			var tools = document.createElement("div");
			tools.className = "table-scroll-tools no-print";
			tools.hidden = true;
			var hint = document.createElement("span");
			hint.id = region.id + "-hint";
			hint.textContent = "Weitere Spalten seitlich ansehen";
			tools.appendChild(hint);
			var describedBy = region.getAttribute("aria-describedby") || "";
			/** Adds a button that scrolls the region by most of its width; direction is -1 (left) or 1 (right). */
			function arrow(direction, label) {
				var button = document.createElement("button");
				button.type = "button";
				button.className = "btn btn--ghost table-scroll-tools__button";
				button.setAttribute("aria-label", label);
				button.setAttribute("aria-controls", region.id);
				var glyph = document.createElementNS("http://www.w3.org/2000/svg", "svg");
				glyph.setAttribute("viewBox", "0 0 24 24");
				glyph.setAttribute("width", "20");
				glyph.setAttribute("height", "20");
				glyph.setAttribute("fill", "none");
				glyph.setAttribute("stroke", "currentColor");
				glyph.setAttribute("stroke-width", "2");
				glyph.setAttribute("stroke-linecap", "round");
				glyph.setAttribute("stroke-linejoin", "round");
				glyph.setAttribute("aria-hidden", "true");
				var path = document.createElementNS("http://www.w3.org/2000/svg", "path");
				path.setAttribute("d", direction < 0 ? "M19 12H5m6 6-6-6 6-6" : "M5 12h14m-6-6 6 6-6 6");
				glyph.appendChild(path);
				button.appendChild(glyph);
				button.addEventListener("click", function () {
					region.scrollBy({ left: direction * Math.max(80, region.clientWidth * .8),
						behavior: window.matchMedia("(prefers-reduced-motion: reduce)").matches ? "instant" : "smooth" });
				});
				tools.appendChild(button);
				return button;
			}
			var labelledBy = (region.getAttribute("aria-labelledby") || "").split(/\s+/).map(function (id) {
				var label = document.getElementById(id);
				return label ? label.textContent.trim() : "";
			}).filter(Boolean).join(" ");
			var tableName = labelledBy || region.getAttribute("aria-label");
			var previous = arrow(-1, tableName + ": nach links scrollen");
			var next = arrow(1, tableName + ": nach rechts scrollen");
			region.before(tools);
			/** Shows the tools only while the table overflows and disables the arrow at each end. */
			function refresh() {
				var max = region.scrollWidth - region.clientWidth;
				var overflow = region.clientWidth > 0 && max > 1;
				if (!authoredTabIndex) {
					if (overflow) region.tabIndex = 0;
					else region.removeAttribute("tabindex");
				}
				tools.hidden = !overflow;
				previous.disabled = region.scrollLeft <= 1;
				next.disabled = region.scrollLeft >= max - 1;
				if (overflow) region.setAttribute("aria-describedby", (describedBy + " " + hint.id).trim());
				else if (describedBy) region.setAttribute("aria-describedby", describedBy);
				else region.removeAttribute("aria-describedby");
			}
			region.addEventListener("scroll", refresh, { passive: true });
			if (typeof ResizeObserver !== "undefined") {
				var observer = new ResizeObserver(refresh);
				observer.observe(region);
				observer.observe(table);
			}
			refreshers.push(refresh);
			refresh();
		});
		/** Re-evaluates every scroll region after layout changes such as resize, disclosure toggles or font loading. */
		function refreshAll() { refreshers.forEach(function (refresh) { refresh(); }); }
		if (refreshers.length) {
			window.addEventListener("resize", refreshAll);
			document.addEventListener("toggle", refreshAll, true);
			if (document.fonts && document.fonts.ready) document.fonts.ready.then(refreshAll);
		}
	})();

	/** Adds navigation/search shortcuts and a help dialog while leaving ordinary text entry unaffected. */
	(function () {
		var nav = { d: "/", n: "/neighbors", s: "/stats", m: "/mahnwesen", y: "/years", p: "/prices" };
		var gPending = false, gTimer = null, helpLastFocus = null;
		var setting = document.querySelector("[data-character-shortcuts]");
		var prefKey = "treckrr-character-shortcuts", enabled = true;
		function loadPreference() {
			try { enabled = localStorage.getItem(prefKey) !== "off"; } catch (_) { /* Keep this page's setting. */ }
			if (setting) setting.checked = enabled;
		}
		loadPreference();
		window.addEventListener("storage", function (event) {
			if (event.key === prefKey || event.key === null) loadPreference();
		});
		if (setting) {
			setting.parentElement.hidden = false;
			setting.addEventListener("change", function () {
				enabled = setting.checked;
				try { localStorage.setItem(prefKey, enabled ? "on" : "off"); } catch (_) { /* Still applies here. */ }
			});
		}
		function typing(el) {
			if (!el) return false;
			var t = (el.tagName || "").toLowerCase();
			return t === "input" || t === "textarea" || t === "select" || el.isContentEditable;
		}
		/** Removes the shortcut help dialog and returns focus to its opener when available. */
		function closeHelp() {
			var ex = document.getElementById("kbd-help");
			if (!ex) return;
			ex.remove();
			if (helpLastFocus && typeof helpLastFocus.focus === "function") helpLastFocus.focus();
			helpLastFocus = null;
		}
		/** Toggles the shortcut reference dialog with an initially focused close control and keyboard focus wrapping. */
		function help() {
			var ex = document.getElementById("kbd-help");
			if (ex) { closeHelp(); return; }
			helpLastFocus = document.activeElement;
			var rows = [
				["Strg K", "Schnellsuche (Palette)"], ["/", "Suche fokussieren"],
				["g d", "Übersicht"], ["g n", "Nachbarn"], ["g s", "Statistik"],
				["g m", "Mahnwesen"], ["g y", "Jahre"], ["g p", "Preise"],
				["?", "Diese Hilfe"], ["Esc", "Schließen"]
			];
			var ov = document.createElement("div");
			ov.id = "kbd-help"; ov.className = "kbd-help"; ov.setAttribute("role", "dialog");
			ov.setAttribute("aria-modal", "true");
			ov.setAttribute("aria-label", "Tastaturkürzel");
			var card = document.createElement("div"); card.className = "kbd-help__card";
			var head = document.createElement("div"); head.className = "kbd-help__head";
			var h = document.createElement("h2"); h.className = "kbd-help__h"; h.textContent = "Tastaturkürzel";
			var close = document.createElement("button"); close.type = "button"; close.className = "btn btn--ghost btn--sm";
			close.textContent = "Schließen"; close.addEventListener("click", closeHelp);
			head.appendChild(h); head.appendChild(close); card.appendChild(head);
			rows.forEach(function (r) {
				var row = document.createElement("div"); row.className = "kbd-help__row";
				var k = document.createElement("kbd"); k.textContent = r[0];
				var d = document.createElement("span"); d.textContent = r[1];
				row.appendChild(k); row.appendChild(d); card.appendChild(row);
			});
			ov.appendChild(card);
			ov.addEventListener("click", function (e) { if (e.target === ov) closeHelp(); });
			/** Closes help on Escape and keeps Tab navigation inside the dialog. */
			ov.addEventListener("keydown", function (e) {
				if (e.key === "Escape") { e.preventDefault(); e.stopPropagation(); closeHelp(); }
				else trapDialogFocus(ov, e);
			});
			document.body.appendChild(ov);
			close.focus();
		}
		/** Dispatches unmodified shortcuts outside editable fields, with a 1.2-second window for g-prefix navigation. */
		document.addEventListener("keydown", function (e) {
			if (e.key === "Escape" && document.getElementById("kbd-help")) { closeHelp(); return; }
			if (!enabled || modalOpen() || e.ctrlKey || e.metaKey || e.altKey || typing(e.target)) {
				gPending = false;
				return;
			}
			if (gPending) {
				gPending = false; clearTimeout(gTimer);
				var url = nav[e.key];
				if (url) { e.preventDefault(); window.location.href = url; }
				return;
			}
			if (e.key === "g") { gPending = true; gTimer = setTimeout(function () { gPending = false; }, 1200); return; }
			if (e.key === "/") {
				var box = document.querySelector('input[type="search"]:not([hidden])');
				if (box) { e.preventDefault(); box.focus(); }
			} else if (e.key === "?") { e.preventDefault(); help(); }
		});
	})();
})();

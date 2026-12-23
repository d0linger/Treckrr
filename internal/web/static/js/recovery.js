// Copy the freshly generated recovery codes to the clipboard.
(function () {
	"use strict";
	var btn = document.querySelector("[data-copy-codes]");
	var list = document.querySelector("[data-codes]");
	if (!btn || !list) return;
	var label = btn.textContent;

	btn.addEventListener("click", function () {
		var codes = Array.prototype.map.call(
			list.querySelectorAll("code"),
			function (c) { return c.textContent.trim(); }
		).join("\n");
		// The codes are shown only once: a failed copy must not look like a success.
		var done = function (copied) {
			btn.textContent = copied ? "Kopiert ✓" : "Kopieren fehlgeschlagen – bitte markieren oder abschreiben";
			setTimeout(function () { btn.textContent = label; }, copied ? 1500 : 6000);
		};
		if (navigator.clipboard && navigator.clipboard.writeText) {
			navigator.clipboard.writeText(codes).then(function () { done(true); }, function () { done(false); });
		} else {
			var copied = false;
			var ta = document.createElement("textarea");
			ta.value = codes;
			document.body.appendChild(ta);
			ta.select();
			try { copied = document.execCommand("copy"); } catch (e) { /* reported below */ }
			document.body.removeChild(ta);
			done(copied);
		}
	});
})();

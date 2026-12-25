package server

import "net/http"

// glossaryTerm is one entry of the help page. ID is the stable anchor that
// inline "?" links on other pages point to.
type glossaryTerm struct {
	ID, Term, Text string
}

// glossary explains Treckrr's own terms in plain language. It holds no data,
// so the page is public: neighbors following a shared link can read it too.
var glossary = []glossaryTerm{
	{"bemessungsgrundlage", "Bemessungsgrundlage", "Die gemeinsam vereinbarte Preisliste: Kosten je PS-Stunde für jede Belastungsstufe und Kosten je Meter Arbeitsbreite und Stunde für jede Maschine. Sie gilt ab einem Jahr und kann von mehreren Abrechnungsjahren genutzt werden. Eine gesperrte Grundlage ändert sich nicht mehr."},
	{"abrechnungsjahr", "Abrechnungsjahr", "Das Jahr, in dem gebucht und abgerechnet wird. Es nutzt eine Bemessungsgrundlage und hat eigene Nachbarn. Ein abgeschlossenes Jahr nimmt keine neuen Buchungen an; Zahlungen bleiben möglich."},
	{"abrechnungstakt", "Abrechnungstakt und Mindestzeit", "Eine Regel der Bemessungsgrundlage für Maschinenstunden aus dem Katalog: Je Einsatz wird mindestens die Mindestzeit verrechnet, längere Einsätze werden auf den Takt aufgerundet (bei 0,25 h werden aus 2,1 h also 2,25 h). Sie gilt für neue und bearbeitete Buchungen; Mannstunden und frei vereinbarte Sätze bleiben genau."},
	{"preisvereinbarung", "Preisvereinbarung", "Ein dauerhafter Rabatt für einen Nachbarn, zum Beispiel ein Familienrabatt, mit Gültigkeitszeitraum. Er mindert den Satz eigener Maschinenstunden aus dem Katalog, wird bei der Buchung festgehalten und steht als „abzgl. … %“ auf Beleg und Rechnung. Offene Buchungen ändern sich erst über die Neuberechnung."},
	{"belastungsstufe", "Belastungsstufe", "Wie stark der Traktor gefordert ist, zum Beispiel leicht, mittel oder schwer. Der Traktorsatz je Stunde ist PS mal Kosten je PS-Stunde der Stufe."},
	{"maschinensatz", "Maschinensatz", "Der Stundensatz einer Maschine: Arbeitsbreite in Metern mal Kosten je Meter und Stunde."},
	{"gespann", "Gespann", "Eine feste Kombination aus Traktor, Belastungsstufe und Maschinen. Sein Stundensatz ist der Traktorsatz plus die Sätze aller Maschinen. Beim Buchen genügt dann die Auswahl des Gespanns."},
	{"buchung", "Buchung", "Eine erbrachte Arbeit für einen Nachbarn mit Datum, Stunden oder Menge und dem Satz, der beim Speichern galt. Spätere Preisänderungen ändern bestehende Buchungen nicht von selbst; dafür gibt es die Neuberechnung."},
	{"neuberechnung", "Neuberechnung", "Zeigt nach einer Preisänderung, welche noch nicht abgerechneten eigenen Leistungen sich ändern würden, und übernimmt sie nach Prüfung in einem Schritt. Festgeschriebene Rechnungen und Leistungen der Nachbarn bleiben unberührt."},
	{"gegenleistung", "Gegenleistung und Verrechnung", "Arbeit, die ein Nachbar für dich erbracht hat, oder eine andere Kontoposition. Sie wird mit deinen Leistungen verrechnet und ändert den offenen Betrag, ohne selbst eine Rechnung zu sein."},
	{"guthaben", "Guthaben", "Ein negativer offener Betrag: Nicht der Nachbar schuldet dir etwas, sondern du ihm, etwa nach Gegenleistungen oder einer Überzahlung."},
	{"zwischenstand", "Zwischenstand", "Ein Link, mit dem ein Nachbar vor der Rechnung seinen Beleg des Jahres sieht: alle Leistungen samt Hinweis, was schon abgerechnet ist, Verrechnung, Zahlungen, den offenen Stand und das Preisblatt. Er kann den Stand bestätigen oder einen Einwand melden, solange eine Korrektur noch eine einfache Änderung ist."},
	{"nachbarportal", "Nachbarportal", "Ein persönlicher Link für einen Nachbarn über alle Jahre: Kontostand, Rechnungen mit PDF und GiroCode, Zwischenstand und Preisblatt, ohne Konto und Passwort. Je nach Freigabe kann der Nachbar dort Arbeit anfragen, selbst gefahrene Maschinenstunden melden oder neue Kontaktdaten vorschlagen. Das Portal bucht nie selbst und ändert keine Stammdaten: Alles landet unter „Anfragen“ und wird erst durch deine Entscheidung zu einer Buchung oder Änderung."},
	{"festschreibung", "Festschreibung", "Das Ausstellen einer Rechnung: Inhalt, Nummer und Beträge werden eingefroren, wie es § 11 UStG verlangt. Danach ändern Buchungen oder Preise die Rechnung nicht mehr; Korrekturen laufen über Storno oder Gutschrift."},
	{"storno", "Storno", "Hebt eine festgeschriebene Rechnung vollständig auf und erzeugt dafür einen eigenen Beleg. Die Rechnungsnummer bleibt belegt; die Leistungen können danach neu abgerechnet werden."},
	{"gutschrift", "Gutschrift", "Mindert eine festgeschriebene Rechnung um einen Betrag, ohne sie aufzuheben, zum Beispiel bei einer Kulanz."},
	{"mahnwesen", "Mahnwesen", "Überfällige Rechnungen nach Zahlungsziel. Von dort gehen Zahlungserinnerung, 1. und 2. Mahnung mit den Gebühren aus den Betriebsdaten hinaus."},
}

// handleHelp renders the glossary.
func (s *Server) handleHelp(w http.ResponseWriter, r *http.Request) {
	data := pageData{"Title": "Hilfe & Begriffe", "Theme": s.themeFromCookie(r), "Glossary": glossary}
	if user := s.currentUser(r); user != nil {
		data = s.newPage(w, r, "Hilfe & Begriffe", "help")
		data["Glossary"] = glossary
	}
	w.Header().Set("Cache-Control", "no-store")
	s.render(w, r, "hilfe", data)
}

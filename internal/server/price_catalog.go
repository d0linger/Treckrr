package server

import (
	"context"

	"github.com/d0linger/treckrr/internal/models"
)

// priceCatalog is what a price basis offers. It is read as a whole: a list that
// silently stayed empty would show or save wrong prices.
type priceCatalog struct {
	Tractors []models.Tractor
	Loads    []models.LoadLevel
	Machines []models.Machine
	Gespanne []models.Gespann
}

// loadPriceCatalog reads the items of a basis. New work is offered the active
// tractors and machines only; prices and old bookings need all of them.
func (s *Server) loadPriceCatalog(ctx context.Context, baseID int64, activeOnly bool) (c priceCatalog, err error) {
	tractors, machines := s.store.ListTractors, s.store.ListMachines
	if activeOnly {
		tractors, machines = s.store.ListActiveTractors, s.store.ListActiveMachines
	}
	if c.Tractors, err = tractors(ctx, baseID); err != nil {
		return c, err
	}
	if c.Loads, err = s.store.ListLoadLevels(ctx, baseID); err != nil {
		return c, err
	}
	if c.Machines, err = machines(ctx, baseID); err != nil {
		return c, err
	}
	c.Gespanne, err = s.store.ListGespanne(ctx, baseID)
	return c, err
}

// bind sets the lists under the names the booking form uses.
func (c priceCatalog) bind(data pageData) {
	data["Tractors"], data["Loads"], data["Machines"], data["Gespanne"] = c.Tractors, c.Loads, c.Machines, c.Gespanne
}

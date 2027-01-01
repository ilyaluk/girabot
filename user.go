package main

import (
	"errors"
	"maps"
	"reflect"
	"slices"
	"sync"
)

// snapshot returns a copy of the user that later changes to u don't reach.
func (u *User) snapshot() User {
	res := *u
	res.Favorites = maps.Clone(u.Favorites)
	res.CurrentTripRating.Reasons = slices.Clone(u.CurrentTripRating.Reasons)
	return res
}

// changedFields returns the names of the fields that differ between a and b.
func changedFields(a, b User) []string {
	var res []string
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	for i := range va.NumField() {
		if !reflect.DeepEqual(va.Field(i).Interface(), vb.Field(i).Interface()) {
			res = append(res, va.Type().Field(i).Name)
		}
	}
	return res
}

// save writes the fields changed since the last read or save. Handlers and the
// trip watch of one rider run at the same time, so writing the whole user would
// undo what the others saved.
func (c *customContext) save() error {
	fields := changedFields(c.saved, *c.user)
	if len(fields) == 0 {
		return nil
	}
	if err := c.s.db.Model(c.user).Select(fields).Updates(c.user).Error; err != nil {
		return err
	}
	c.saved = c.user.snapshot()
	return nil
}

func (s *server) riderLock(uid int64) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.riderLocks[uid]; !ok {
		s.riderLocks[uid] = &sync.Mutex{}
	}
	return s.riderLocks[uid]
}

// withRiderLock runs f with a freshly read user and saves it afterwards. Changes
// to the trip and its rating go through here, one at a time per rider. It must
// not be nested.
func (c *customContext) withRiderLock(f func() error) (err error) {
	mu := c.s.riderLock(c.user.ID)
	mu.Lock()
	defer mu.Unlock()

	if err := c.save(); err != nil {
		return err
	}
	var fresh User
	if err := c.s.db.First(&fresh, c.user.ID).Error; err != nil {
		return err
	}
	*c.user = fresh
	c.saved = c.user.snapshot()

	// Deferred so that it runs under the lock even if f panics.
	defer func() {
		if saveErr := c.save(); saveErr != nil {
			// Leave nothing for a later save, which could undo someone else's.
			*c.user = c.saved.snapshot()
			err = errors.Join(err, saveErr)
		}
	}()
	return f()
}

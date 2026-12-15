package club_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/tanapoom1997/club-registration/apps/api-go/internal/apperr"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/club"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/config"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/db"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/pgtest"
	"github.com/tanapoom1997/club-registration/apps/api-go/internal/seattest"
)

// Go: the club service's statements one at a time (seattest.FailEveryStatement). The HTTP
// behaviour is ported from admin-clubs.test.ts and admin-promote.test.ts in package httpapi.

func snapshotOf(t *testing.T, q db.Querier) string {
	t.Helper()
	var s string
	err := q.QueryRow(t.Context(), `SELECT concat_ws(' | ',
       (SELECT string_agg(c::text, ',' ORDER BY id) FROM clubs c),
       (SELECT string_agg(g::text, ',' ORDER BY round_id, student_id) FROM registrations g),
       (SELECT string_agg(w::text, ',' ORDER BY id) FROM waitlist_entries w),
       (SELECT string_agg(e::text, ',' ORDER BY id) FROM registration_events e))`).Scan(&s)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func newPool(t *testing.T, url string) *db.Pool {
	t.Helper()
	pool, err := db.NewPool(t.Context(), url, config.DefaultPool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestEveryStatementFailureIsReturned(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL())
	adminID := seattest.CreateUser(t, pool, "admin")
	// An open round whose full club has two students waiting, and an advisor.
	roundID := seattest.CreateOpenRound(t, pool, 1)
	clubID := seattest.CreateClub(t, pool, roundID, seattest.UniqueCode(t),
		seattest.ClubOptions{Capacity: seattest.Capacity(1)})
	if _, err := pool.Exec(t.Context(), `INSERT INTO club_advisors (club_id, full_name, phone)
     VALUES ($1, 'ครูสมมติ', '080-000-0004')`, clubID); err != nil {
		t.Fatal(err)
	}
	students := seattest.CreateStudents(t, pool, 3, seattest.StudentOptions{})
	seattest.RegisterDirectly(t, pool, roundID, students[0], clubID)
	for _, waiter := range students[1:] {
		if _, err := pool.Exec(t.Context(), `INSERT INTO waitlist_entries (round_id, student_id, club_id, created_at)
       VALUES ($1, $2, $3, clock_timestamp())`, roundID, waiter, clubID); err != nil {
			t.Fatal(err)
		}
	}
	name, capacity := "ชื่อใหม่สมมติ", 3
	snapshot := func(t *testing.T) string { return snapshotOf(t, pool) }

	for _, tc := range []struct {
		name string
		op   func(ctx context.Context, q db.Querier) error
	}{
		{"list a round's clubs", func(ctx context.Context, q db.Querier) error {
			resp, err := club.ListOfRoundOn(ctx, q, roundID, time.Now(), config.DefaultQueue)
			if err == nil && (len(resp.Clubs) != 1 || len(resp.Clubs[0].Advisors) != 1) {
				return fmt.Errorf("clubs %+v", resp.Clubs)
			}
			return err
		}},
		{"raise a capacity and promote", func(ctx context.Context, q db.Querier) error {
			c, promotions, err := club.Update(ctx, q, clubID, club.Changes{Name: &name, Capacity: &capacity}, adminID)
			if err == nil && (len(promotions) != 2 || c.Registered != 3) {
				return fmt.Errorf("%d promotions, club %+v", len(promotions), c)
			}
			return err
		}},
		{"rename without promoting", func(ctx context.Context, q db.Querier) error {
			_, promotions, err := club.Update(ctx, q, clubID, club.Changes{Name: &name}, adminID)
			if err == nil && len(promotions) != 0 {
				return fmt.Errorf("%d promotions", len(promotions))
			}
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seattest.FailEveryStatement(t, pool, snapshot, tc.op)
		})
	}

	t.Run("a pool that cannot begin a snapshot gives its error back", func(t *testing.T) {
		broken := newPool(t, pg.AppURL())
		broken.Close()
		if _, err := club.ListOfRound(t.Context(), broken, roundID, time.Now(), config.DefaultQueue); err == nil {
			t.Error("no error")
		}
	})
}

func TestBusinessErrors(t *testing.T) {
	pg := pgtest.StartMigrated(t)
	pool := newPool(t, pg.AppURL())
	roundID := seattest.CreateUpcomingRound(t, pool, 1)
	clubID := seattest.CreateClub(t, pool, roundID, seattest.UniqueCode(t), seattest.ClubOptions{})
	update := func(id int, c club.Changes) error {
		return db.WithTx(t.Context(), pool, func(tx pgx.Tx) error {
			_, _, err := club.Update(t.Context(), tx, id, c, 1)
			return err
		})
	}
	code := func(err error) apperr.Code {
		var appErr *apperr.Error
		if errors.As(err, &appErr) {
			return appErr.Code
		}
		return ""
	}
	negative, two := -1, 2
	if _, err := pool.Exec(t.Context(), "UPDATE clubs SET registered = 5 WHERE id = $1", clubID); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		err  error
		want apperr.Code
	}{
		{"an unknown club", update(2_000_000_000, club.Changes{Capacity: &negative}), apperr.NotFound},
		{"a capacity below the registered count", update(clubID, club.Changes{Capacity: &two}), apperr.CapacityBelowRegistered},
		// Validation keeps such a capacity out; the DB's own CHECK still refuses it.
		{"a negative capacity", update(clubID, club.Changes{Capacity: &negative}), apperr.ValidationError},
		{"an unknown round", func() error {
			_, err := club.ListOfRound(t.Context(), pool, 2_000_000_000, time.Now(), config.DefaultQueue)
			return err
		}(), apperr.NotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := code(tc.err); got != tc.want {
				t.Errorf("got %v, want %s", tc.err, tc.want)
			}
		})
	}
}

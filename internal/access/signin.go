package access

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/jackc/pgx/v5"
)

// Login is a Person signed in with one of their accounts, as a session
// remembers them. It says who they are, and nothing about what they may do.
type Login struct {
	PersonID  uuid.UUID
	AccountID uuid.UUID
	// Epoch is the Person's when they signed in. Signing them out everywhere
	// moves theirs on.
	Epoch int64
}

// ErrUnfitName is an account whose name can't be a Person's: it is blank, an
// address, or holds characters that nobody would see.
var ErrUnfitName = errors.New("the account's name is blank, an address or not plain text")

// ErrSignedOut is a Login that no longer counts: its Person was signed out
// everywhere, or its account is no longer theirs.
var ErrSignedOut = errors.New("the Person was signed out")

// SignIn returns the Login of the Person whose account it is, found by its
// issuer and subject alone, and gives them the account's name of today. The
// first time an account is seen it creates its Person, with no access.
//
// The caller has checked that the account is who signed in. A Person who is
// disabled or erased gets a Login too, with which Check allows nothing. An
// error other than ErrUnfitName means the database gave no answer.
func (a *Access) SignIn(ctx context.Context, account Account) (Login, error) {
	account.Name = strings.TrimSpace(account.Name)
	if !fitName(account.Name) {
		return Login{}, ErrUnfitName
	}
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	in, err := a.recognize(ctx, account)
	if errors.Is(err, ErrNoPerson) {
		// One change at a time, so of two first sign-ins of an account the
		// second finds the Person the first created. Only a first one waits
		// for its turn.
		err = a.change(ctx, func(tx pgx.Tx) error {
			_, _, err := findPerson(ctx, tx, account.Issuer, account.Subject)
			if !errors.Is(err, ErrNoPerson) {
				return err
			}
			person, err := createPerson(ctx, tx, account)
			if err != nil {
				return err
			}
			return recordSignIn(ctx, tx, person)
		})
		if err == nil {
			in, err = a.recognize(ctx, account)
		}
	}
	if err != nil {
		return Login{}, fmt.Errorf("signing in: %w", err)
	}
	return in, nil
}

// recognize returns the Login of the Person whose account it is, and gives
// them its name, or returns ErrNoPerson.
func (a *Access) recognize(ctx context.Context, account Account) (in Login, err error) {
	// Whoever was erased stays without a name.
	if _, err := a.db.Exec(ctx, `UPDATE person SET display_name = $3 FROM identity_account
		WHERE person.id = person_id AND issuer = $1 AND subject = $2 AND deleted_at IS NULL AND display_name <> $3`,
		account.Issuer, account.Subject, account.Name); err != nil {
		return Login{}, err
	}
	err = a.db.QueryRow(ctx, `SELECT person.id, identity_account.id, session_epoch
		FROM identity_account JOIN person ON person.id = person_id WHERE issuer = $1 AND subject = $2`,
		account.Issuer, account.Subject).Scan(&in.PersonID, &in.AccountID, &in.Epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return Login{}, ErrNoPerson
	}
	return in, err
}

// recordSignIn appends to history that person was created by signing in for
// the first time. It is the one change that is neither the Developer's nor an
// Organization's: the Person made it, for themselves.
func recordSignIn(ctx context.Context, tx pgx.Tx, person uuid.UUID) error {
	_, err := tx.Exec(ctx, `INSERT INTO access_event(action, actor_id, affected, before_state, after_state)
		VALUES ($1, $2, $2, '{}', '{}')`, personCreated, person)
	return err
}

// SignedIn returns the name of the Person in signed in as, or ErrSignedOut
// when that no longer counts. The name is empty for a Person who was erased. An
// error other than ErrSignedOut means the database gave no answer.
func (a *Access) SignedIn(ctx context.Context, in Login) (name string, err error) {
	ctx, cancel := context.WithTimeout(ctx, a.timeout)
	defer cancel()
	err = a.db.QueryRow(ctx, `SELECT coalesce(display_name, '') FROM identity_account JOIN person ON person.id = person_id
		WHERE identity_account.id = $1 AND person.id = $2 AND session_epoch = $3`, in.AccountID, in.PersonID, in.Epoch).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrSignedOut
	}
	if err != nil {
		return "", fmt.Errorf("looking for who signed in: %w", err)
	}
	return name, nil
}

// fitName tells whether name can be shown to other people as a Person's: one
// line with a letter or a digit in it, that is no address. Characters that
// nobody sees, such as those that turn the text around, could pass one name
// for another. Joiners are the exception, since some languages write with them.
func fitName(name string) bool {
	if !utf8.ValidString(name) || strings.ContainsAny(name, "@\uff20\ufe6b") {
		return false
	}
	legible := false
	for _, r := range name {
		legible = legible || unicode.IsLetter(r) || unicode.IsNumber(r)
		// Letters that show nothing, such as the Hangul fillers.
		blank := unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r)
		joiner := r == '\u200c' || r == '\u200d'
		if blank || !unicode.IsGraphic(r) && !joiner {
			return false
		}
	}
	return legible
}

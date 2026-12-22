package auth

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/Luffy-nani/tomato-dispatch/internal/platform"
)

const BcryptCost = 10

var dummyPasswordHash = func() []byte {
	hash, _ := bcrypt.GenerateFromPassword([]byte("dummy-password"), BcryptCost)
	return hash
}()

type Registration struct {
	Email          string   `json:"email" validate:"required,emailtrim,max=254"`
	Password       string   `json:"password" validate:"required,min=8,max=72,bcryptmax"`
	Name           string   `json:"name" validate:"required,max=200"`
	Role           string   `json:"role" validate:"required,oneof=customer restaurant rider"`
	RestaurantName string   `json:"restaurant_name" validate:"required_if=Role restaurant,omitempty,max=200"`
	Lat            *float64 `json:"lat" validate:"required_if=Role restaurant,omitempty,gte=-90,lte=90"`
	Lng            *float64 `json:"lng" validate:"required_if=Role restaurant,omitempty,gte=-180,lte=180"`
}

type LoginRequest struct {
	Email    string `json:"email" validate:"required,emailtrim,max=254"`
	Password string `json:"password" validate:"required,min=8,max=72,bcryptmax"`
}

type User struct {
	ID        string `json:"id"`
	Email     string `json:"email,omitempty"`
	Name      string `json:"name,omitempty"`
	Role      string `json:"role"`
	ProfileID string `json:"profile_id"`
}

type AuthResponse struct {
	Token string `json:"token"`
	User  User   `json:"user"`
}

type Service struct {
	db     *pgxpool.Pool
	issuer *TokenIssuer
}

func NewService(db *pgxpool.Pool, issuer *TokenIssuer) *Service {
	return &Service{db: db, issuer: issuer}
}

func (s *Service) Register(ctx context.Context, request Registration) (AuthResponse, error) {
	email := strings.ToLower(strings.TrimSpace(request.Email))
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(request.Password), BcryptCost)
	if err != nil {
		return AuthResponse{}, platform.Validation(map[string]any{"fields": map[string]string{
			"password": "must be at most 72 characters",
		}})
	}

	tx, err := s.db.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return AuthResponse{}, platform.Internal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var user User
	// The unique index arbitrates concurrent registrations without a check-then-insert race.
	err = tx.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, role, name)
		VALUES ($1, $2, $3, $4)
		RETURNING id::text, email, name, role
	`, email, string(passwordHash), request.Role, request.Name).Scan(&user.ID, &user.Email, &user.Name, &user.Role)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return AuthResponse{}, platform.Conflict("email already registered")
		}
		return AuthResponse{}, platform.Internal(err)
	}

	switch request.Role {
	case "restaurant":
		err = tx.QueryRow(ctx, `
			INSERT INTO restaurants (user_id, name, lat, lng)
			VALUES ($1, $2, $3, $4)
			RETURNING id::text
		`, user.ID, request.RestaurantName, *request.Lat, *request.Lng).Scan(&user.ProfileID)
	case "rider":
		err = tx.QueryRow(ctx, `
			INSERT INTO riders (user_id)
			VALUES ($1)
			RETURNING id::text
		`, user.ID).Scan(&user.ProfileID)
	}
	if err != nil {
		return AuthResponse{}, platform.Internal(err)
	}
	token, err := s.issuer.Issue(user.ID, user.Role, user.ProfileID)
	if err != nil {
		return AuthResponse{}, platform.Internal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return AuthResponse{}, platform.Internal(err)
	}
	return AuthResponse{Token: token, User: user}, nil
}

func (s *Service) Login(ctx context.Context, request LoginRequest) (AuthResponse, error) {
	email := strings.ToLower(strings.TrimSpace(request.Email))
	var user User
	var passwordHash string
	err := s.db.QueryRow(ctx, `
		SELECT id::text, email, name, role, password_hash
		FROM users WHERE email = $1
	`, email).Scan(&user.ID, &user.Email, &user.Name, &user.Role, &passwordHash)
	if errors.Is(err, pgx.ErrNoRows) {
		_ = bcrypt.CompareHashAndPassword(dummyPasswordHash, []byte(request.Password))
		return AuthResponse{}, invalidCredentials()
	}
	if err != nil {
		return AuthResponse{}, platform.Internal(err)
	}
	if bcrypt.CompareHashAndPassword([]byte(passwordHash), []byte(request.Password)) != nil {
		return AuthResponse{}, invalidCredentials()
	}
	if err := s.loadProfileID(ctx, &user); err != nil {
		return AuthResponse{}, platform.Internal(err)
	}
	token, err := s.issuer.Issue(user.ID, user.Role, user.ProfileID)
	if err != nil {
		return AuthResponse{}, platform.Internal(err)
	}
	return AuthResponse{Token: token, User: user}, nil
}

func (s *Service) loadProfileID(ctx context.Context, user *User) error {
	switch user.Role {
	case "restaurant":
		return s.db.QueryRow(ctx, "SELECT id::text FROM restaurants WHERE user_id = $1", user.ID).Scan(&user.ProfileID)
	case "rider":
		return s.db.QueryRow(ctx, "SELECT id::text FROM riders WHERE user_id = $1", user.ID).Scan(&user.ProfileID)
	default:
		return nil
	}
}

func (s *Service) SeedAdmin(ctx context.Context, email, password string) error {
	if email == "" || password == "" {
		return nil
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if utf8.RuneCountInString(password) < 8 || len(password) > 72 {
		return errors.New("ADMIN_PASSWORD must be between 8 and 72 characters")
	}
	passwordHash, err := bcrypt.GenerateFromPassword([]byte(password), BcryptCost)
	if err != nil {
		return errors.New("ADMIN_PASSWORD must be at most 72 bytes")
	}
	_, err = s.db.Exec(ctx, `
		INSERT INTO users (email, password_hash, role, name)
		VALUES ($1, $2, 'admin', 'Admin')
		ON CONFLICT (email) DO NOTHING
	`, email, string(passwordHash))
	return err
}

func invalidCredentials() error {
	return platform.Unauthenticated("invalid email or password")
}

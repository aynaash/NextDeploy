// Package envstore reads dotenv files and offers a small generic key/value
// store seeded from them.
package envstore

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/aynaash/nextdeploy/v2/shared"
)

type Store[T any] struct {
	data     map[string]T
	filename string
}

// keyValueParts is the number of parts in a KEY=VALUE line.
const keyValueParts = 2

// Errors returned by Store and GetEnv; check them with errors.Is.
var (
	ErrKeyExists   = errors.New("key already exists")
	ErrKeyNotFound = errors.New("key not found")
	ErrEnvNotFound = errors.New("environment variable not found")
)

// storeLogger returns the package logger.
func storeLogger() *shared.Logger {
	return shared.PackageLogger("ENV", "🌱 ENV")
}

type Option[T any] func(*Store[T]) error

func WithEnvFile[T any](filename string) Option[T] {
	return func(store *Store[T]) error {
		store.filename = filename

		envData, err := ReadEnvFile(filename)
		if err != nil {
			return err
		}

		for k := range envData {
			var value T

			store.data[k] = value
		}

		return nil
	}
}

func New[T any](opts ...Option[T]) (*Store[T], error) {
	store := &Store[T]{
		data:     make(map[string]T),
		filename: "",
	}

	for _, opt := range opts {
		err := opt(store)
		if err != nil {
			return nil, err
		}
	}

	return store, nil
}

func (s *Store[T]) Create(key string, value T) error {
	if _, exists := s.data[key]; exists {
		return fmt.Errorf("%w: %s", ErrKeyExists, key)
	}

	s.data[key] = value

	return nil
}

// Read returns the value stored under key, or ErrKeyNotFound.
//
//nolint:ireturn // T is the store's type parameter, not an interface chosen by Read.
func (s *Store[T]) Read(key string) (T, error) {
	value, exists := s.data[key]
	if !exists {
		return value, fmt.Errorf("%w: %s", ErrKeyNotFound, key)
	}

	return value, nil
}

func (s *Store[T]) Update(key string, value T) error {
	if _, exists := s.data[key]; !exists {
		return fmt.Errorf("%w: %s", ErrKeyNotFound, key)
	}

	s.data[key] = value

	return nil
}

func (s *Store[T]) Delete(key string) error {
	if _, exists := s.data[key]; !exists {
		return fmt.Errorf("%w: %s", ErrKeyNotFound, key)
	}

	delete(s.data, key)

	return nil
}

func (s *Store[T]) GetEnv(key string) (string, error) {
	if value, exists := os.LookupEnv(key); exists {
		return value, nil
	}

	if s.filename != "" {
		envData, err := ReadEnvFile(s.filename)
		if err != nil {
			return "", err
		}

		if value, exists := envData[key]; exists {
			return value, nil
		}
	}

	return "", fmt.Errorf("%w: %s", ErrEnvNotFound, key)
}

// ReadEnvFile parses a dotenv-format file (KEY=VALUE per line, # comments
// supported, blank lines ignored) and returns a flat map. Lines without `=`
// are skipped silently. The caller is responsible for the file path.
func ReadEnvFile(filename string) (map[string]string, error) {
	// #nosec G304
	file, err := os.Open(filename)
	if err != nil {
		// Wrapped with %w: callers test for a missing file with
		// errors.Is(err, fs.ErrNotExist), which sees through the wrap.
		return nil, fmt.Errorf("read env file: %w", err)
	}

	logger := storeLogger()
	logger.Debug("Reading env file: %v", filename)

	defer func() {
		closeErr := file.Close()
		if closeErr != nil {
			logger.Error("Failed to close env file: %v", closeErr)
		}
	}()

	env := make(map[string]string)

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		key, value, ok := parseEnvLine(scanner.Text())
		if ok {
			env[key] = value
		}
	}

	err = scanner.Err()
	if err != nil {
		return nil, fmt.Errorf("read env file %s: %w", filename, err)
	}

	return env, nil
}

// parseEnvLine splits one dotenv line into a trimmed key and value. Blank
// lines, # comments and lines without `=` report ok=false.
func parseEnvLine(raw string) (key, value string, ok bool) {
	line := strings.TrimSpace(raw)
	if line == "" || strings.HasPrefix(line, "#") {
		return "", "", false
	}

	parts := strings.SplitN(line, "=", keyValueParts)
	if len(parts) != keyValueParts {
		return "", "", false
	}

	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), true
}

func CreateFn[T any](key string, value T) func(*Store[T]) error {
	return func(s *Store[T]) error {
		return s.Create(key, value)
	}
}

func ReadFn[T any](key string, consume func(T) error) func(*Store[T]) error {
	return func(s *Store[T]) error {
		value, err := s.Read(key)
		if err != nil {
			return err
		}

		return consume(value)
	}
}

func UpdateFn[T any](key string, value T) func(*Store[T]) error {
	return func(s *Store[T]) error {
		return s.Update(key, value)
	}
}

func DeleteFn[T any](key string) func(*Store[T]) error {
	return func(s *Store[T]) error {
		return s.Delete(key)
	}
}

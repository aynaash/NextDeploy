// Package secrets stores application secrets, encrypts them at rest with
// AES-256-GCM, manages the per-app master key, and encrypts whole files
// (.env, nextdeploy.yml) for transfer to a server.
package secrets

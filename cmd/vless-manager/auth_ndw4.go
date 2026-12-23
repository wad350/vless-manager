package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha3"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"net/http"

	"golang.org/x/crypto/argon2"
)

var errKeeneticNDW4NoChallenge = errors.New("keenetic offered NDW2 instead of an NDW4 challenge")

type keeneticNDW4Challenge struct {
	Salt    string `json:"salt"`
	Nonce   string `json:"nonce"`
	Iter    uint32 `json:"iter"`
	Memcost uint32 `json:"memcost"`
}

func keeneticNDW4Data(headers http.Header, target any) error {
	encoded := headers.Get("X-NDM-Data")
	if len(encoded) == 0 || len(encoded) > 8192 {
		return errors.New("keenetic NDW4 response data is missing or oversized")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return errors.New("keenetic NDW4 response data is not base64")
	}
	if err := json.Unmarshal(data, target); err != nil {
		return errors.New("keenetic NDW4 response data is not valid JSON")
	}
	return nil
}

func keeneticNDW4Keys(ctx context.Context, password string, challenge keeneticNDW4Challenge) ([]byte, []byte, []byte, error) {
	salt, saltErr := base64.StdEncoding.DecodeString(challenge.Salt)
	// Bound both allocation and CPU work before invoking Argon2. Only one
	// authentication attempt can derive a key at a time, including on MIPS.
	if saltErr != nil || len(salt) != 16 || len(challenge.Nonce) < 16 || len(challenge.Nonce) > 256 ||
		challenge.Iter < 1 || challenge.Iter > 8 || challenge.Memcost < 8 ||
		challenge.Memcost > 16*1024 || uint64(challenge.Iter)*uint64(challenge.Memcost) > 64*1024 {
		return nil, nil, nil, fmt.Errorf("keenetic NDW4 challenge parameters are invalid or exceed the resource limit (salt_bytes=%d nonce_chars=%d iter=%d memory_kib=%d)",
			len(salt), len(challenge.Nonce), challenge.Iter, challenge.Memcost)
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	key := argon2.IDKey([]byte(password), salt, challenge.Iter, challenge.Memcost, 1, 64)
	defer clear(key)
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	client := keeneticNDW4HMAC(key, "NDW4 Interactive Client Key")
	stored := sha3.Sum512(client)
	server := keeneticNDW4HMAC(key, "NDW4 Interactive Server Key")
	return client, stored[:], server, nil
}

func keeneticNDW4HMAC(key []byte, message string) []byte {
	h := hmac.New(func() hash.Hash { return sha3.New512() }, key)
	h.Write([]byte(message))
	return h.Sum(nil)
}

func keeneticNDW4Proof(key, signature []byte) string {
	proof := make([]byte, len(key))
	for i := range key {
		proof[i] = key[i] ^ signature[i]
	}
	return base64.StdEncoding.EncodeToString(proof)
}

func keeneticNDW4Authenticate(ctx context.Context, client *http.Client, url, login, password string) error {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	clientNonce := base64.StdEncoding.EncodeToString(nonce)
	status, headers, err := keeneticAuthRequest(ctx, client, url, map[string]string{"login": login, "nonce": clientNonce})
	if err != nil {
		return fmt.Errorf("keenetic NDW4 challenge: %w", err)
	}
	if status != http.StatusUnauthorized {
		return fmt.Errorf("keenetic NDW4 challenge returned status %d", status)
	}
	// On 5.2.3 some accounts get a list of methods instead of a challenge.
	// Only negotiate here, before sending a proof, never on malformed data.
	if len(headers.Values("X-NDM-Data")) == 0 && keeneticOffersNDW2(headers) {
		return errKeeneticNDW4NoChallenge
	}
	var challenge keeneticNDW4Challenge
	if err := keeneticNDW4Data(headers, &challenge); err != nil {
		return err
	}
	clientKey, storedKey, serverKey, err := keeneticNDW4Keys(ctx, password, challenge)
	if err != nil {
		return err
	}
	defer clear(clientKey)
	defer clear(storedKey)
	defer clear(serverKey)
	message := fmt.Sprintf("login1=%s,nonce1=%s;iter2=%d,memcost2=%d,nonce2=%s,salt2=%s;login3=%s,nonce3=%s",
		login, clientNonce, challenge.Iter, challenge.Memcost, challenge.Nonce, challenge.Salt, login, challenge.Nonce)
	status, headers, err = keeneticAuthRequest(ctx, client, url, map[string]string{
		"login": login, "nonce": challenge.Nonce, "proof": keeneticNDW4Proof(clientKey, keeneticNDW4HMAC(storedKey, message)),
	})
	if err != nil {
		return fmt.Errorf("keenetic NDW4 proof: %w", err)
	}
	if status != http.StatusUnauthorized {
		return fmt.Errorf("keenetic NDW4 proof returned status %d", status)
	}
	var response struct {
		Signature string `json:"signature"`
	}
	if err := keeneticNDW4Data(headers, &response); err != nil {
		return err
	}
	signature, err := base64.StdEncoding.DecodeString(response.Signature)
	if err != nil || len(signature) != 64 {
		return errors.New("keenetic NDW4 server signature is malformed")
	}
	if !hmac.Equal(signature, keeneticNDW4HMAC(serverKey, message)) {
		return errInvalidCredentials
	}
	status, _, err = keeneticAuthRequest(ctx, client, url, map[string]string{
		"login": login, "nonce": challenge.Nonce,
		"signature-proof": keeneticNDW4Proof(clientKey, keeneticNDW4HMAC(storedKey, message+";signature4="+response.Signature)),
	})
	if err != nil {
		return fmt.Errorf("keenetic NDW4 session: %w", err)
	}
	if status == http.StatusUnauthorized {
		return errInvalidCredentials
	}
	if status != http.StatusOK {
		return fmt.Errorf("keenetic NDW4 session returned status %d", status)
	}
	return nil
}

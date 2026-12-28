package auth

import (
	"errors"
	"strings"
	"testing"
)

func TestPasswordHashAndVerify(t *testing.T) {
	h := NewPasswordHasher()
	password := "correct horse battery staple"

	first, err := h.Hash(password)
	if err != nil {
		t.Fatalf("Hash() error = %v", err)
	}
	second, err := h.Hash(password)
	if err != nil {
		t.Fatalf("second Hash() error = %v", err)
	}

	const wantPrefix = "$argon2id$v=19$m=65536,t=3,p=2$"
	if !strings.HasPrefix(first, wantPrefix) {
		t.Errorf("Hash() = %q, want prefix %q", first, wantPrefix)
	}
	if strings.Count(first, "$") != 5 {
		t.Errorf("Hash() = %q, want five $ separators", first)
	}
	if strings.Contains(first, password) {
		t.Error("Hash() contains the plaintext password")
	}
	if first == second {
		t.Error("two hashes of the same password are identical; salts are not unique")
	}

	ok, err := h.Verify(password, first)
	if err != nil || !ok {
		t.Errorf("Verify(correct) = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = h.Verify(password, second)
	if err != nil || !ok {
		t.Errorf("Verify(correct, second hash) = (%v, %v), want (true, nil)", ok, err)
	}
	ok, err = h.Verify("wrong password value", first)
	if err != nil || ok {
		t.Errorf("Verify(wrong) = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestPasswordVerifyRejectsInvalidHashes(t *testing.T) {
	h := NewPasswordHasher()
	valid, err := h.Hash("correct horse battery staple")
	if err != nil {
		t.Fatalf("Hash() error = %v", err)
	}
	parts := strings.Split(valid, "$")
	if len(parts) != 6 {
		t.Fatalf("unexpected hash format %q", valid)
	}
	tamperedKey := parts[5]
	if tamperedKey[0] == 'A' {
		tamperedKey = "B" + tamperedKey[1:]
	} else {
		tamperedKey = "A" + tamperedKey[1:]
	}

	cases := map[string]string{
		"empty":            "",
		"plaintext":        "correct horse battery staple",
		"wrong algorithm":  strings.Replace(valid, "$argon2id$", "$argon2i$", 1),
		"wrong version":    strings.Replace(valid, "v=19", "v=16", 1),
		"unknown field":    strings.Replace(valid, "m=65536,t=3,p=2", "m=65536,t=3,p=2,x=1", 1),
		"reordered params": strings.Replace(valid, "m=65536,t=3,p=2", "t=3,m=65536,p=2", 1),
		"memory too low":   strings.Replace(valid, "m=65536", "m=1024", 1),
		"memory too high":  strings.Replace(valid, "m=65536", "m=1048576", 1),
		"iterations zero":  strings.Replace(valid, "t=3", "t=0", 1),
		"parallelism zero": strings.Replace(valid, "p=2", "p=0", 1),
		"parallelism huge": strings.Replace(valid, "p=2", "p=256", 1),
		"short salt":       "$argon2id$v=19$m=65536,t=3,p=2$YWJj$" + parts[5],
		"padded salt":      "$argon2id$v=19$m=65536,t=3,p=2$" + parts[4] + "==$" + parts[5],
		"bad salt base64":  "$argon2id$v=19$m=65536,t=3,p=2$!!!$" + parts[5],
		"short key":        "$argon2id$v=19$m=65536,t=3,p=2$" + parts[4] + "$YWJj",
		"bad key base64":   "$argon2id$v=19$m=65536,t=3,p=2$" + parts[4] + "$!!!",
		"extra part":       valid + "$extra",
		"missing part":     strings.Join(parts[:5], "$"),
	}
	for name, encoded := range cases {
		t.Run(name, func(t *testing.T) {
			ok, err := h.Verify("correct horse battery staple", encoded)
			if ok || !errors.Is(err, ErrInvalidPasswordHash) {
				t.Errorf("Verify() = (%v, %v), want (false, ErrInvalidPasswordHash)", ok, err)
			}
			if err != nil && encoded != "" && strings.Contains(err.Error(), encoded) {
				t.Error("error includes the encoded hash")
			}
		})
	}

	t.Run("tampered key", func(t *testing.T) {
		tampered := strings.Join(append(parts[:5:5], tamperedKey), "$")
		ok, err := h.Verify("correct horse battery staple", tampered)
		if err != nil || ok {
			t.Errorf("Verify(tampered) = (%v, %v), want (false, nil)", ok, err)
		}
	})
}

func TestPasswordHashRejectsInvalidParameters(t *testing.T) {
	params := DefaultPasswordParams()
	params.Parallelism = 0
	h := newPasswordHasher(params)
	if _, err := h.Hash("correct horse battery staple"); err == nil {
		t.Error("Hash() with invalid parameters error = nil, want error")
	}
}

func TestPasswordHashingConcurrencyLimit(t *testing.T) {
	h := newPasswordHasher(DefaultPasswordParams())
	encoded, err := h.Hash("correct horse battery staple")
	if err != nil {
		t.Fatalf("Hash() error = %v", err)
	}

	for i := 0; i < maxConcurrentPasswordHashes; i++ {
		h.slots <- struct{}{}
	}
	defer func() {
		for i := 0; i < maxConcurrentPasswordHashes; i++ {
			<-h.slots
		}
	}()

	if _, err := h.Hash("another password value"); !errors.Is(err, ErrPasswordHashingBusy) {
		t.Errorf("Hash() at capacity error = %v, want ErrPasswordHashingBusy", err)
	}
	if ok, err := h.Verify("correct horse battery staple", encoded); ok || !errors.Is(err, ErrPasswordHashingBusy) {
		t.Errorf("Verify() at capacity = (%v, %v), want (false, ErrPasswordHashingBusy)", ok, err)
	}
}

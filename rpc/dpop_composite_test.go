package rpc_test

import (
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/ttab/elephantine"
	"github.com/ttab/elephantine/internal/testservice"
	"github.com/ttab/elephantine/rpc"
	"github.com/ttab/elephantine/test"
	"github.com/ttab/hybridsig"
)

// mldsa65SignatureSize is the size of the ML-DSA half of an ML-DSA-65-ES256
// signature.
const mldsa65SignatureSize = 3309

func newCompositeDeviceKey(t *testing.T) (*hybridsig.PrivateKey, string) {
	t.Helper()

	key, err := hybridsig.GenerateKey(hybridsig.MLDSA65ES256())
	test.Mustf(t, err, "generate the composite device key")

	jkt, err := rpc.DPoPThumbprintAKP(key.PublicKey())
	test.Mustf(t, err, "compute the composite key thumbprint")

	return key, jkt
}

// TestDPoPCompositeProof checks ML-DSA-65-ES256 proofs for a token bound to a
// composite device key, on both stacks.
func TestDPoPCompositeProof(t *testing.T) {
	var (
		d        = newDelegate(t)
		s        = newDelegateStack(t, d, &rpc.DPoPOptions{PublicURL: publicURL})
		key, jkt = newCompositeDeviceKey(t)
	)

	claims := d.Claims(t)
	claims.Confirmation = &elephantine.Confirmation{JKT: jkt}

	token := d.Sign(t, claims)

	other, _ := newCompositeDeviceKey(t)

	composite := func(p proof) proof {
		p.Composite = key

		return p
	}

	jwk := func(change func(k map[string]any)) proof {
		return composite(proof{Tamper: func(h map[string]any, _ jwt.MapClaims) {
			k, _ := h["jwk"].(map[string]any)
			change(k)
		}})
	}

	header := func(change func(h map[string]any)) proof {
		return composite(proof{Tamper: func(h map[string]any, _ jwt.MapClaims) {
			change(h)
		}})
	}

	signature := func(change func(sig []byte) []byte) proof {
		return composite(proof{MutateSignature: change})
	}

	refused := map[string]struct {
		proof  proof
		reason string
	}{
		"es256_with_the_ec_key": {proof{}, reasonKeyMismatch},
		"other_composite_key": {
			proof{Composite: other}, reasonKeyMismatch,
		},
		"kid_in_jwk": {jwk(func(k map[string]any) {
			k["kid"] = jkt
		}), reasonJWKMembers},
		"priv_in_jwk": {jwk(func(k map[string]any) {
			k["priv"] = key.JWK("").Priv
		}), reasonJWKMembers},
		"unknown_jwk_member": {jwk(func(k map[string]any) {
			k["use"] = "sig"
		}), reasonJWKMembers},
		"ec_member_in_jwk": {jwk(func(k map[string]any) {
			k["crv"] = "P-256"
		}), reasonJWKMembers},
		"no_jwk_alg": {jwk(func(k map[string]any) {
			delete(k, "alg")
		}), reasonJWKMembers},
		"jwk_alg_mismatch": {jwk(func(k map[string]any) {
			k["alg"] = "ML-DSA-65-Ed25519"
		}), "does not match"},
		"jwk_member_not_a_string": {jwk(func(k map[string]any) {
			k["kty"] = []string{"AKP"}
		}), "not a string"},
		"padded_pub": {jwk(func(k map[string]any) {
			k["pub"] = k["pub"].(string) + "=="
		}), "invalid jwk"},
		"short_pub": {jwk(func(k map[string]any) {
			p, _ := k["pub"].(string)
			k["pub"] = p[:len(p)-4]
		}), "invalid jwk"},
		"other_header_alg": {header(func(h map[string]any) {
			h["alg"] = "ML-DSA-87-ES384"
		}), `unsupported alg "ML-DSA-87-ES384"`},
		"crit_header": {header(func(h map[string]any) {
			h["crit"] = []string{"exp"}
		}), "crit"},
		"wrong_typ": {header(func(h map[string]any) {
			h["typ"] = "JWT"
		}), reasonWrongTyp},
		"no_jwk": {header(func(h map[string]any) {
			delete(h, "jwk")
		}), "no jwk"},
		"mldsa_half_broken": {signature(func(sig []byte) []byte {
			sig[100] ^= 1

			return sig
		}), reasonBadSignature},
		"ecdsa_half_broken": {signature(func(sig []byte) []byte {
			sig[len(sig)-1] ^= 1

			return sig
		}), reasonBadSignature},
		"ecdsa_half_raw_r_s": {
			signature(rawECDSAHalf(t)), reasonBadSignature,
		},
		"mldsa_half_alone": {signature(func(sig []byte) []byte {
			return sig[:mldsa65SignatureSize]
		}), reasonBadSignature},
		"trailing_byte": {signature(func(sig []byte) []byte {
			return append(sig, 0)
		}), reasonBadSignature},
		"wrong_htu": {composite(proof{
			URL: publicURL + "/elsewhere",
		}), reasonWrongHTU},
		"wrong_ath": {composite(proof{Token: "other"}), reasonWrongATH},
	}

	for name, c := range refused {
		t.Run(name, func(t *testing.T) {
			for proto, client := range boundClients(t, s, d, token, c.proof) {
				t.Run(proto, func(t *testing.T) {
					_, err := client.Echo(t.Context(),
						&testservice.EchoRequest{Message: echoMessage})

					test.IsRPCError(t, err, connect.CodeUnauthenticated)

					if !strings.Contains(err.Error(), c.reason) {
						t.Fatalf("expected %q in the error, got %v",
							c.reason, err)
					}
				})
			}
		})
	}

	t.Run("valid", func(t *testing.T) {
		for proto, client := range boundClients(t, s, d, token, composite(proof{})) {
			t.Run(proto, func(t *testing.T) {
				_, err := client.Echo(t.Context(),
					&testservice.EchoRequest{Message: echoMessage})
				test.Mustf(t, err, "accept the composite proof")
			})
		}
	})

	t.Run("composite proof for an ec-bound token", func(t *testing.T) {
		ecToken := d.Sign(t, d.Claims(t))

		for proto, client := range boundClients(t, s, d, ecToken, composite(proof{})) {
			t.Run(proto, func(t *testing.T) {
				_, err := client.Echo(t.Context(),
					&testservice.EchoRequest{Message: echoMessage})
				test.IsRPCError(t, err, connect.CodeUnauthenticated)
			})
		}
	})
}

// TestDPoPCompositeNotASigningMethod checks that accepting composite proofs
// does not make the composite algorithm a JWT signing method, which would
// let it near access token validation.
func TestDPoPCompositeNotASigningMethod(t *testing.T) {
	if jwt.GetSigningMethod(rpc.DPoPCompositeAlgorithm) != nil {
		t.Fatal("the composite algorithm is registered as a JWT signing method")
	}
}

type dpopVectors struct {
	JWK         string `json:"jwk"`
	Thumbprint  string `json:"thumbprint"`
	AccessToken string `json:"access_token"`
	Claims      string `json:"claims"`
	Proof       string `json:"proof"`
	ProofHedged string `json:"proof_hedged"`
	Invalid     []struct {
		Name  string `json:"name"`
		Proof string `json:"proof"`
	} `json:"invalid"`
}

// TestDPoPCompositeVectors checks the verifier against the DPoP vectors of
// the hybrid signatures design: an ML-DSA-65-ES256 key and proofs made with
// it.
func TestDPoPCompositeVectors(t *testing.T) {
	data, err := os.ReadFile("testdata/dpop-vectors.json")
	test.Mustf(t, err, "read the vectors")

	var v dpopVectors

	err = json.Unmarshal(data, &v)
	test.Mustf(t, err, "decode the vectors")

	var claims struct {
		HTM string `json:"htm"`
		HTU string `json:"htu"`
		IAT int64  `json:"iat"`
	}

	err = json.Unmarshal([]byte(v.Claims), &claims)
	test.Mustf(t, err, "decode the vector claims")

	var jwk hybridsig.JWK

	err = json.Unmarshal([]byte(v.JWK), &jwk)
	test.Mustf(t, err, "decode the vector JWK")

	pub, err := jwk.PublicKey()
	test.Mustf(t, err, "parse the vector JWK")

	jkt, err := rpc.DPoPThumbprintAKP(pub)
	test.Mustf(t, err, "compute the thumbprint")

	if jkt != v.Thumbprint {
		t.Fatalf("thumbprint %q, want %q", jkt, v.Thumbprint)
	}

	base, path, _ := strings.Cut(strings.TrimPrefix(claims.HTU, "https://"), "/")

	verify := func(proof string) error {
		dv, err := rpc.NewDPoPVerifier(prometheus.NewRegistry(), rpc.DPoPOptions{
			PublicURL: "https://" + base,
			Now: func() time.Time {
				return time.Unix(claims.IAT, 0)
			},
		})
		test.Mustf(t, err, "create the verifier")

		return dv.Verify(t.Context(), rpc.DPoPRequest{
			Proofs:      []string{proof},
			Method:      claims.HTM,
			Path:        "/" + path,
			AccessToken: v.AccessToken,
			JKT:         v.Thumbprint,
		})
	}

	test.Mustf(t, verify(v.Proof), "verify the deterministic proof")
	test.Mustf(t, verify(v.ProofHedged), "verify the hedged proof")

	for _, inv := range v.Invalid {
		t.Run(inv.Name, func(t *testing.T) {
			if verify(inv.Proof) == nil {
				t.Fatal("the proof was accepted")
			}
		})
	}

	t.Run("raw r||s made here", func(t *testing.T) {
		i := strings.LastIndexByte(v.Proof, '.')

		sig, err := base64.RawURLEncoding.DecodeString(v.Proof[i+1:])
		test.Mustf(t, err, "decode the signature")

		proof := v.Proof[:i+1] + base64.RawURLEncoding.EncodeToString(
			rawECDSAHalf(t)(sig))

		if verify(proof) == nil {
			t.Fatal("the proof was accepted")
		}
	})

	t.Run("DPoPThumbprintAKP refuses other suites", func(t *testing.T) {
		k, err := hybridsig.GenerateKey(hybridsig.MLDSA87ES384())
		test.Mustf(t, err, "generate the key")

		_, err = rpc.DPoPThumbprintAKP(k.PublicKey())
		if err == nil {
			t.Fatal("an ML-DSA-87-ES384 key was given a thumbprint")
		}
	})
}

// rawECDSAHalf re-encodes the DER ECDSA half of a composite signature as the
// fixed-width r||s of an ES256 JWS.
func rawECDSAHalf(t *testing.T) func(sig []byte) []byte {
	t.Helper()

	return func(sig []byte) []byte {
		var rs struct {
			R, S *big.Int
		}

		rest, err := asn1.Unmarshal(sig[mldsa65SignatureSize:], &rs)
		test.Mustf(t, err, "decode the ECDSA half")

		if len(rest) != 0 {
			t.Fatal("trailing bytes after the ECDSA half")
		}

		raw := make([]byte, 64)

		rs.R.FillBytes(raw[:32])
		rs.S.FillBytes(raw[32:])

		return append(sig[:mldsa65SignatureSize:mldsa65SignatureSize], raw...)
	}
}

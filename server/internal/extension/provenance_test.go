package extension

import "testing"

func TestVerifiedProvenanceBindsPackageAndCurrentTrust(t *testing.T) {
	_, first := newPrivateKey(t)
	_, second := newPrivateKey(t)
	market := func(spec, signer string, keys ...string) MarketRecord {
		return MarketRecord{ID: "source", Spec: spec, TrustedKeys: keys,
			Signature: MarketSignature{State: SigSigned, KeyID: MarketKeyID(signer)}}
	}
	const private = "github:example/catalog"
	unsigned := MarketRecord{ID: "source", Spec: private, Signature: MarketSignature{State: SigUnsigned}}
	official := market(Official.Spec, Official.SigningKey)
	wrongPin := official
	wrongPin.SigningKey = first
	bad := unsigned
	bad.Signature.State = SigInvalid
	changed := market(private, first, first)
	changed.Signature.State = SigKeyChanged
	for _, test := range []struct {
		name   string
		market MarketRecord
		key    string
		want   string
		valid  bool
	}{
		{"official", official, Official.SigningKey, "official_signed", true},
		{"wrong official signer", official, first, "invalid", false},
		{"wrong saved pin", wrongPin, Official.SigningKey, "invalid", false},
		{"spoofed official", market(private, Official.SigningKey, Official.SigningKey), Official.SigningKey, "invalid", false},
		{"no trusted keys", unsigned, "", "unsigned", true},
		{"keys added after install", market(private, first, first), "", "unsigned", true},
		{"keyless market removed", MarketRecord{}, "", "unsigned", true},
		{"last key removed", unsigned, first, "key_removed", false},
		{"private", market(private, first, first), first, "third_party_signed", true},
		{"rotation overlap", market(private, second, first, second), first, "third_party_signed", true},
		{"old signer removed", market(private, second, second), first, "key_removed", false},
		{"catalog mismatch", market(private, second, first), first, "invalid", false},
		{"failed verification without a key", bad, "", "invalid", false},
		{"quarantined", changed, first, "invalid", false},
		{"missing market", MarketRecord{}, first, "invalid", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			record := Record{Source: SourceInstalled, ID: "sample", Origin: MarketOrigin("source", "sample"), MarketKey: test.key}
			source := record.VerifiedProvenance(test.market)
			if source.String() != test.want || source.Valid() != test.valid {
				t.Fatalf("got %s (valid %t), want %s (valid %t)", source, source.Valid(), test.want, test.valid)
			}
		})
	}
	if verifiedSigner(private, "", []string{first}).Valid() {
		t.Fatal("accepted an unsigned new package from a keyed market")
	}
	for _, record := range []Record{{Source: SourceDev}, {Source: SourceInstalled, Origin: "upload:example.zip"}} {
		if source := record.VerifiedProvenance(official); source != Unsigned() {
			t.Errorf("%s with no market was classified as %s", record.Source, source)
		}
	}
}

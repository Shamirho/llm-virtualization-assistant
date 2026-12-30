package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"vm-assistant/gateway/internal/policy"
)

func main() {
	op := flag.String("op", "", "operation name (e.g. clone_vm, power_start, delete_vm)")
	prov := flag.String("provider", "", "provider name (proxmox or esxi)")
	target := flag.String("target", "", "target vm_id (empty for clone_vm)")
	paramsJSON := flag.String("params", "{}", "JSON object of params")
	actor := flag.String("actor", "amirho", "actor name")
	ttlSec := flag.Int("ttl", 300, "token TTL in seconds")
	flag.Parse()

	secret := os.Getenv("APPROVAL_HMAC_SECRET")
	if secret == "" {
		fmt.Fprintln(os.Stderr, "APPROVAL_HMAC_SECRET env var is required")
		os.Exit(1)
	}

	var params map[string]any
	if err := json.Unmarshal([]byte(*paramsJSON), &params); err != nil {
		fmt.Fprintf(os.Stderr, "invalid -params JSON: %v\n", err)
		os.Exit(1)
	}

	planHash, err := policy.PlanHash(*op, *prov, *target, params)
	if err != nil {
		fmt.Fprintf(os.Stderr, "plan hash failed: %v\n", err)
		os.Exit(1)
	}

	token, err := policy.IssueToken(secret, policy.TokenClaims{
		PlanHash: planHash,
		Op:       *op,
		Actor:    *actor,
		Exp:      time.Now().Add(time.Duration(*ttlSec) * time.Second).Unix(),
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "issue token failed: %v\n", err)
		os.Exit(1)
	}

	out, _ := json.Marshal(map[string]string{
		"plan_hash": planHash,
		"token":     token,
	})
	fmt.Println(string(out))
}
package main

import (
	"context"
	_ "embed"
	"sort"
	"text/template"

	"github.com/zydo/subactl/api"
)

// guideText is the guide for agents. The tables of refusal reasons and
// termination codes are filled in from package api, so that they cannot
// drift from what the daemon returns.
//
//go:embed guide.md
var guideText string

var guideTmpl = template.Must(template.New("guide").Parse(guideText))

type adviceRow struct {
	Code              int
	Name              string
	Meaning, Reaction string
}

func guideData() map[string][]adviceRow {
	var codes, reasons []adviceRow
	for _, c := range api.Codes() {
		a := api.CodeAdvice(c)
		codes = append(codes, adviceRow{Code: c, Name: api.CodeName(c), Meaning: a.Meaning, Reaction: a.Reaction})
	}
	sort.Slice(codes, func(i, j int) bool { return codes[i].Code < codes[j].Code })
	for _, r := range api.Reasons() {
		a := api.ReasonAdvice(r)
		reasons = append(reasons, adviceRow{Name: r, Meaning: a.Meaning, Reaction: a.Reaction})
	}
	return map[string][]adviceRow{"Codes": codes, "Reasons": reasons}
}

// guide prints the guide. It needs no daemon, so that a harness can read
// it before anything runs, for instance to put it in a system prompt.
func (c *cli) guide(_ context.Context, args []string) (int, error) {
	if err := c.flags("guide").Parse(args); err != nil {
		return 2, err
	}
	if err := guideTmpl.Execute(c.out, guideData()); err != nil {
		return 1, err
	}
	return 0, nil
}

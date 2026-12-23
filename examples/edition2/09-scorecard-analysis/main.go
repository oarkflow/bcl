// Scorecard + decision analysis example.
//
//	go run ./examples/edition2/09-scorecard-analysis
package main

import (
	"fmt"
	"log"

	"github.com/oarkflow/bcl"
)

const scorecardSrc = `
scorecard "credit_score" {
  base 300
  clamp 300..850

  characteristic "payment_history" weight 0.35 {
    when applicant.late_payments == 0 => +180
    when applicant.late_payments <= 2 => +60 reason_code "LATE_PAYMENTS"
    when _ => -80 reason_code "LATE_PAYMENTS"
  }
  characteristic "utilization" weight 0.30 {
    when applicant.utilization < 0.3 => +140
    when applicant.utilization < 0.7 => +40 reason_code "HIGH_UTILIZATION"
    when _ => -60 reason_code "HIGH_UTILIZATION"
  }
  characteristic "income" weight 0.35 {
    when applicant.income >= 100000 => +90
    when applicant.income >= 50000 => +30 reason_code "LOW_INCOME"
    when _ => -40 reason_code "LOW_INCOME"
  }

  band {
    >= 750 => approve
    >= 600 => require_review
    _ => deny
  }
}
`

func main() {
	card, err := bcl.ParseScorecard([]byte(scorecardSrc))
	if err != nil {
		log.Fatal(err)
	}
	for _, applicant := range []map[string]any{
		{"applicant": map[string]any{"late_payments": 0, "utilization": 0.2, "income": 120000}},
		{"applicant": map[string]any{"late_payments": 5, "utilization": 0.9, "income": 20000}},
	} {
		result, err := card.Evaluate(applicant)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("score=%v band=%s reasons=%v\n", result.Score, result.Band, result.ReasonCodes)
		for _, c := range result.Characteristics {
			fmt.Printf("  %-16s %+v (%s)\n", c.Name, c.Points, c.Condition)
		}
	}
}

package main

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
)

const modeManual = "Manual"

// formatCombinedDebug renders baseline and dynamic debug info as a single two-column GFM table
// with B2 rows at the top, a blank separator row, then B3 rows below.
func formatCombinedDebug(baseline BaselineDebugInfo, dynamic DynamicDebugInfo) string {
	var rows [][2]string

	if baseline.SafetyReason != "" {
		rows = append(rows, [2]string{modeSafety, baseline.SafetyReason})
	} else {
		modes := make([]ModeState, len(baseline.Modes))
		copy(modes, baseline.Modes)
		sort.Slice(modes, func(i, j int) bool { return modes[i].Watts > modes[j].Watts })
		if len(modes) > 0 && modes[0].Watts != 0 {
			rows = append(rows, [2]string{modes[0].Name, fmt.Sprintf("%.0f", modes[0].Watts)})
		}
		if baseline.CapReason != "" {
			rows = append(rows, [2]string{"Gen Cap", fmt.Sprintf("%.0fW (%s)", baseline.CapW, baseline.CapReason)})
		}
		if baseline.Battery2LowVoltage {
			rows = append(rows, [2]string{"Low Voltage", fmt.Sprintf("%d @ %.2fV", baseline.Battery2VoltageMaxInv, baseline.Battery2VoltageMin)})
		}
	}

	rows = append(rows, [2]string{"", ""})
	mode := modeManual
	if dynamic.Auto {
		mode = dynamic.Priority
	}
	rows = append(rows, [2]string{"**B3**", mode})
	rows = append(rows, [2]string{"Setpoint", fmt.Sprintf("%.0fW", dynamic.Setpoint)})
	if dynamic.HeadroomActive {
		rows = append(rows, [2]string{"Headroom", fmt.Sprintf("%.0fW", dynamic.Headroom)})
	}
	if dynamic.CarCharging != "" {
		rows = append(rows, [2]string{"Car", dynamic.CarCharging})
	}
	if dynamic.CCLOverflowW > 0 {
		rows = append(rows, [2]string{"CCL+", fmt.Sprintf("%.0fW", dynamic.CCLOverflowW)})
	}
	if dynamic.CCLChargeMaxW < dynamicMaxChargeW {
		rows = append(rows, [2]string{"CCL Chg", fmt.Sprintf("%.0fW", dynamic.CCLChargeMaxW)})
	}
	if dynamic.CVLOverflowW > 0 {
		rows = append(rows, [2]string{"CVL+", fmt.Sprintf("%.0fW", dynamic.CVLOverflowW)})
	}
	if dynamic.B3ChargeMaxW < dynamicMaxChargeW {
		rows = append(rows, [2]string{"Charge Limit", fmt.Sprintf("%.0fW", dynamic.B3ChargeMaxW)})
	}
	rows = append(rows, [2]string{"Exp. Final", fmt.Sprintf("%.1fkWh", dynamic.B3ExpectedFinalKwh)})
	if dynamic.B3DischargeMaxW < dynamicMaxDischargeW {
		rows = append(rows, [2]string{"Discharge Limit", fmt.Sprintf("%.0fW", dynamic.B3DischargeMaxW)})
	}
	if dynamic.PWOffsetW != 0 {
		rows = append(rows, [2]string{"PW Offset", fmt.Sprintf("%+.0fW", dynamic.PWOffsetW)})
	}
	if dynamic.ExportCapW < dynamicMaxDischargeW {
		rows = append(rows, [2]string{"Export Limit", fmt.Sprintf("%.0fW", dynamic.ExportCapW)})
	}
	// Voltage rows appear only while the voltage limit is holding or throttling
	// (bus at/above the relax threshold), or curtailed with no reading. The
	// ceiling always tracks just above actual output, so its value alone says
	// nothing; once the bus is high, the pair moving together is what
	// distinguishes settling from hunting.
	if dynamic.CableNetW >= powerhouseTransferLimitW {
		rows = append(rows, [2]string{"Cable Net", fmt.Sprintf("%.0fW", dynamic.CableNetW)})
	}
	voltageActive := dynamic.BusVoltage >= voltageRelaxV ||
		(dynamic.BusVoltage == 0 && dynamic.VoltageCapW < dynamicMaxDischargeW)
	if voltageActive {
		if dynamic.BusVoltage > 0 {
			rows = append(rows, [2]string{"Bus V", fmt.Sprintf("%.1fV", dynamic.BusVoltage)})
		}
		rows = append(rows, [2]string{"Volt Limit", fmt.Sprintf("%.0fW", dynamic.VoltageCapW)})
	}

	// The frequency limit shows while the frequency is in its band, or once released
	// while it is still recovering and either low (≤3kW, the voltage ceiling's base) or
	// near the setpoint. A high limit climbing back well above the output says nothing.
	// Zero frequency is an unset debug struct, not a reading.
	freqNearSetpoint := -dynamic.Setpoint >= dynamic.FreqCapW*(1-constraintProximity)
	freqActive := dynamic.GridFreqHz >= freqCapStartHz ||
		dynamic.FreqCapW <= voltageCapBaseW ||
		freqNearSetpoint
	if dynamic.GridFreqHz > 0 && dynamic.FreqCapW < dynamicMaxDischargeW && freqActive {
		limit := fmt.Sprintf("%.0fW", dynamic.FreqCapW)
		if dynamic.FreqPrefW > 0 {
			limit = fmt.Sprintf("%.0f/%.0fW", dynamic.FreqCapW, dynamic.FreqPrefW)
		}
		rows = append(rows, [2]string{"Freq Limit", limit})
	}

	var sb strings.Builder
	sb.WriteString("| B2 | Value |\n")
	sb.WriteString("|---|---:|\n")
	for _, r := range rows {
		fmt.Fprintf(&sb, "| %s | %s |\n", r[0], r[1])
	}
	return sb.String()
}

// debugAggregatorWorker collects debug info from both controllers and publishes
// a combined GFM table to input_text.powerhouse_control_debug on change.
func debugAggregatorWorker(
	ctx context.Context,
	baselineChan <-chan BaselineDebugInfo,
	dynamicChan <-chan DynamicDebugInfo,
	sender *MQTTSender,
) {
	log.Println("Debug aggregator started")

	var latestBaseline BaselineDebugInfo
	var latestDynamic DynamicDebugInfo
	var lastOutput string

	publish := func() {
		output := formatCombinedDebug(latestBaseline, latestDynamic)
		if output == lastOutput {
			return
		}
		sender.CallService("input_text", "set_value", "input_text.powerhouse_control_debug", map[string]any{haServiceValueKey: output})
		lastOutput = output
	}

	for {
		select {
		case info := <-baselineChan:
			latestBaseline = info
			publish()
		case info := <-dynamicChan:
			latestDynamic = info
			publish()
		case <-ctx.Done():
			log.Println("Debug aggregator stopped")
			return
		}
	}
}

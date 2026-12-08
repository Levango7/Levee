package mysql

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/executor"
)

const (
	replicaDrainTimeout = 30 * time.Second
	replicaStartTimeout = 30 * time.Second
	replicaPollInterval = 200 * time.Millisecond

	replicaStatusSQL       = "SHOW REPLICA STATUS\\G"
	legacyReplicaStatusSQL = "SHOW SLAVE STATUS\\G"
	serverVarsSQL          = "SELECT @@GLOBAL.server_uuid, @@GLOBAL.gtid_mode, @@GLOBAL.gtid_executed, @@GLOBAL.read_only, @@GLOBAL.super_read_only"
	replicaDrainedSQL      = `SELECT GTID_SUBSET(
  (SELECT RECEIVED_TRANSACTION_SET FROM performance_schema.replication_connection_status WHERE CHANNEL_NAME = ''),
  @@GLOBAL.gtid_executed)`
)

type replicaStatus struct {
	fields map[string]string
}

func (s replicaStatus) value(name string) string { return s.fields[name] }

type replicaServerVars struct {
	uuid          string
	gtidMode      string
	executed      string
	readOnly      string
	superReadOnly string
}

var replicaFieldNamePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z_ ]*$`)
var replicaGTIDSetPattern = regexp.MustCompile(`^[0-9A-Fa-f:,\-\r\n\t ]*$`)

var replicaStatusAliases = map[string]string{
	"Source_Host":         "Master_Host",
	"Source_User":         "Master_User",
	"Source_Port":         "Master_Port",
	"Replica_IO_Running":  "Slave_IO_Running",
	"Replica_SQL_Running": "Slave_SQL_Running",
}

var replicaStatusFieldNames = map[string]bool{
	"Master_Host":        true,
	"Master_User":        true,
	"Master_Port":        true,
	"Channel_Name":       true,
	"Auto_Position":      true,
	"Slave_IO_Running":   true,
	"Slave_SQL_Running":  true,
	"Last_IO_Errno":      true,
	"Last_SQL_Errno":     true,
	"Retrieved_Gtid_Set": true,
	"Executed_Gtid_Set":  true,
}

// replicaSwitch repoints an existing GTID replica to an already-promoted
// sibling. It deliberately does not elect or promote the new primary.
func (m *Module) replicaSwitch(ctx context.Context, input executor.ModuleInput) (*executor.ModuleOutput, error) {
	newPrimary, err := stringArg(input.Args, "new_primary")
	if err != nil {
		return nil, fmt.Errorf("mysql.replica_switch: %w", err)
	}
	if err := validateHost("new_primary host", newPrimary); err != nil {
		return nil, fmt.Errorf("mysql.replica_switch: %w", err)
	}
	confirm, _ := stringOk(input.Args, "confirm")
	if confirm != "yes" {
		return nil, fmt.Errorf("mysql.replica_switch: replica topology changes are irreversible (R2); refusing without confirm=yes (mark the step irreversible: true and pass confirm=yes)")
	}
	if rawPassword, present := input.Args["password"]; present {
		password, valid := rawPassword.(string)
		if !valid || password != "" {
			return nil, fmt.Errorf("mysql.replica_switch: args.password is not supported; the existing replication user and password are preserved")
		}
	}

	conn := connFromArgs(input)
	status, err := readReplicaStatus(ctx, input.Channel, conn)
	if err != nil {
		return nil, fmt.Errorf("mysql.replica_switch: %w", err)
	}
	if err := validateReplicaStatus(status); err != nil {
		return nil, fmt.Errorf("mysql.replica_switch: %w", err)
	}
	targetVars, err := readReplicaServerVars(ctx, input.Channel, conn)
	if err != nil {
		return nil, fmt.Errorf("mysql.replica_switch: read target server state: %w", err)
	}
	if targetVars.gtidMode != "ON" {
		return nil, fmt.Errorf("mysql.replica_switch: target must have gtid_mode=ON")
	}
	if targetVars.superReadOnly != "1" {
		return nil, fmt.Errorf("mysql.replica_switch: target must remain super_read_only=1 during the switch; refusing concurrent local writes")
	}
	// A replica's gtid_executed also contains its OWN local transactions (system
	// setup, local bookkeeping). Those can never exist on the candidate and must
	// not be demanded of it. The transactions that matter are the ones this
	// replica retrieved from its source; the candidate must contain all of them
	// so no received transaction is lost when the target repoints.
	retrieved := strings.TrimSpace(status.value("Retrieved_Gtid_Set"))
	if retrieved == "" {
		return nil, fmt.Errorf("mysql.replica_switch: target has retrieved no source transactions; refusing a switch with no coverage proof")
	}
	candidateConn := conn
	candidateConn.Host = newPrimary
	candidateConn.Database = ""
	if err := checkReplicaCandidate(ctx, input.Channel, candidateConn, targetVars, retrieved); err != nil {
		return nil, fmt.Errorf("mysql.replica_switch: %w", err)
	}
	if replicaHealthyAt(status, newPrimary) {
		return &executor.ModuleOutput{ExitCode: 0, Stdout: "replica already follows " + newPrimary + " with healthy IO and SQL threads", Changed: false}, nil
	}

	if err := runReplicaMutation(ctx, input.Channel, conn, "STOP REPLICA IO_THREAD", "STOP SLAVE IO_THREAD"); err != nil {
		return nil, replicaSwitchStoppedError("stop IO thread", err)
	}
	if status.value("Slave_SQL_Running") != "Yes" {
		if err := runReplicaMutation(ctx, input.Channel, conn, "START REPLICA SQL_THREAD", "START SLAVE SQL_THREAD"); err != nil {
			return nil, replicaSwitchStoppedError("start SQL thread for relay drain", err)
		}
	}
	drained, err := waitForReplicaDrain(ctx, input.Channel, conn)
	if err != nil {
		return nil, replicaSwitchStoppedError("drain relay log", err)
	}
	if err := runReplicaMutation(ctx, input.Channel, conn, "STOP REPLICA SQL_THREAD", "STOP SLAVE SQL_THREAD"); err != nil {
		return nil, replicaSwitchStoppedError("stop drained SQL thread", err)
	}
	if err := checkReplicaCandidate(ctx, input.Channel, candidateConn, targetVars, drained.value("Retrieved_Gtid_Set")); err != nil {
		return nil, replicaSwitchStoppedError("recheck candidate after relay drain", err)
	}

	// Omitting SOURCE_USER/SOURCE_PASSWORD (or MASTER_USER/MASTER_PASSWORD) is
	// intentional: MySQL retains both existing values. Supplying either would
	// hard-code topology-specific credentials or put a secret into the SQL
	// stream. The modern statement is tried first; 5.7-era servers get the
	// legacy spelling only when the modern one is a syntax error.
	switchSQL := fmt.Sprintf("CHANGE REPLICATION SOURCE TO SOURCE_HOST='%s', SOURCE_AUTO_POSITION=1", newPrimary)
	legacySwitchSQL := fmt.Sprintf("CHANGE MASTER TO MASTER_HOST='%s', MASTER_AUTO_POSITION=1", newPrimary)
	if err := runReplicaMutation(ctx, input.Channel, conn, switchSQL, legacySwitchSQL); err != nil {
		return nil, replicaSwitchStoppedError("change replication source (replication may be stopped or already repointed)", err)
	}
	if err := runReplicaMutation(ctx, input.Channel, conn, "START REPLICA", "START SLAVE"); err != nil {
		return nil, replicaSwitchStoppedError("start replica after repoint", err)
	}
	if err := waitForReplicaHealthy(ctx, input.Channel, conn, newPrimary); err != nil {
		return nil, replicaSwitchStoppedError("verify new replication health", err)
	}
	return &executor.ModuleOutput{
		ExitCode: 0,
		Stdout:   "replica repointed to " + newPrimary + "; GTID coverage, writable candidate, relay drain, and healthy IO/SQL threads verified",
		Changed:  true,
	}, nil
}

func validateReplicaStatus(status replicaStatus) error {
	for _, name := range []string{
		"Master_User", "Channel_Name", "Auto_Position", "Slave_IO_Running", "Slave_SQL_Running",
		"Last_IO_Errno", "Last_SQL_Errno", "Retrieved_Gtid_Set", "Executed_Gtid_Set",
	} {
		if _, ok := status.fields[name]; !ok {
			return fmt.Errorf("SHOW REPLICA STATUS/SHOW SLAVE STATUS is missing required field %s", name)
		}
	}
	if status.value("Channel_Name") != "" {
		return fmt.Errorf("mysql.replica_switch supports only the default replication channel, got %q", status.value("Channel_Name"))
	}
	if status.value("Master_Host") == "" {
		return fmt.Errorf("target is not configured as a replica")
	}
	if status.value("Master_User") == "" {
		return fmt.Errorf("target has no existing replication user to preserve")
	}
	if status.value("Auto_Position") != "1" {
		return fmt.Errorf("target must use MASTER_AUTO_POSITION=1 before the switch")
	}
	return nil
}

func readReplicaStatus(ctx context.Context, ch channel.Channel, conn mysqlConn) (replicaStatus, error) {
	out, err := runMysqlReadNamed(ctx, ch, conn, replicaStatusSQL)
	if err != nil {
		return replicaStatus{}, fmt.Errorf("read replica status: %w", err)
	}
	if out.ExitCode != 0 && replicaSyntaxError(out.Stderr) {
		// MySQL 5.7 does not understand SHOW REPLICA STATUS. Retry only a
		// syntax error: auth, connection and privilege failures are real and
		// must not be masked by a second dialect.
		out, err = runMysqlReadNamed(ctx, ch, conn, legacyReplicaStatusSQL)
		if err != nil {
			return replicaStatus{}, fmt.Errorf("read replica status (legacy syntax): %w", err)
		}
	}
	if out.ExitCode != 0 {
		return replicaStatus{}, fmt.Errorf("SHOW REPLICA STATUS/SHOW SLAVE STATUS failed: %s", strings.TrimSpace(out.Stderr))
	}
	return parseReplicaStatus(out.Stdout)
}

// replicaSyntaxError reports whether the server rejected the statement as
// invalid syntax (MySQL 1064). Only that class is safe to retry with the
// pre-8.0.22 spelling; everything else is a real failure.
func replicaSyntaxError(stderr string) bool {
	return strings.Contains(stderr, "ERROR 1064") || strings.Contains(strings.ToLower(stderr), "syntax")
}

func parseReplicaStatus(raw string) (replicaStatus, error) {
	fields := map[string]string{}
	current := ""
	for _, line := range strings.Split(raw, "\n") {
		key, value, hasColon := strings.Cut(line, ":")
		key = strings.TrimSpace(key)
		if canonical, ok := replicaStatusAliases[key]; ok {
			key = canonical
		}
		if hasColon && replicaFieldNamePattern.MatchString(key) {
			current = ""
			if !replicaStatusFieldNames[key] {
				continue
			}
			if _, duplicate := fields[key]; duplicate {
				return replicaStatus{}, fmt.Errorf("SHOW SLAVE STATUS returned multiple channels or duplicate field %q", key)
			}
			fields[key] = strings.TrimSpace(value)
			current = key
			continue
		}
		continuation := strings.TrimSpace(line)
		if current != "" && continuation != "" && !strings.HasPrefix(continuation, "***") {
			fields[current] += "\n" + continuation
		}
	}
	if len(fields) == 0 {
		return replicaStatus{}, fmt.Errorf("target returned no replica status; configure a GTID replica before switching")
	}
	return replicaStatus{fields: fields}, nil
}

func readReplicaServerVars(ctx context.Context, ch channel.Channel, conn mysqlConn) (replicaServerVars, error) {
	out, err := runMysqlRead(ctx, ch, conn, serverVarsSQL)
	if err != nil {
		return replicaServerVars{}, err
	}
	if out.ExitCode != 0 {
		return replicaServerVars{}, fmt.Errorf("read server variables failed: %s", strings.TrimSpace(out.Stderr))
	}
	parts := strings.Split(strings.TrimSpace(out.Stdout), "\t")
	if len(parts) != 5 {
		return replicaServerVars{}, fmt.Errorf("server variables returned %d columns, want 5", len(parts))
	}
	for i := range parts {
		parts[i] = strings.ReplaceAll(parts[i], `\n`, "\n")
	}
	vars := replicaServerVars{uuid: parts[0], gtidMode: parts[1], executed: parts[2], readOnly: parts[3], superReadOnly: parts[4]}
	if vars.uuid == "" {
		return replicaServerVars{}, fmt.Errorf("server returned an empty server_uuid")
	}
	if err := validateReplicaGTIDSet(vars.executed); err != nil {
		return replicaServerVars{}, err
	}
	return vars, nil
}

func checkReplicaCandidate(ctx context.Context, ch channel.Channel, conn mysqlConn, target replicaServerVars, requiredGTID string) error {
	candidate, err := readReplicaServerVars(ctx, ch, conn)
	if err != nil {
		return fmt.Errorf("read candidate new primary: %w", err)
	}
	if candidate.uuid == target.uuid {
		return fmt.Errorf("candidate and target have the same server_uuid; refusing a self-repoint")
	}
	if candidate.gtidMode != "ON" {
		return fmt.Errorf("candidate new primary must have gtid_mode=ON")
	}
	if candidate.readOnly != "0" || candidate.superReadOnly != "0" {
		return fmt.Errorf("candidate new primary is not writable (read_only=%s super_read_only=%s)", candidate.readOnly, candidate.superReadOnly)
	}
	return requireReplicaGTIDSubset(ctx, ch, conn, requiredGTID, candidate.executed)
}

func validateReplicaGTIDSet(set string) error {
	if len(set) > 1<<20 {
		return fmt.Errorf("GTID set exceeds the 1 MiB safety limit")
	}
	if !replicaGTIDSetPattern.MatchString(set) {
		return fmt.Errorf("server returned an unreadable GTID set")
	}
	return nil
}

func requireReplicaGTIDSubset(ctx context.Context, ch channel.Channel, conn mysqlConn, subset, superset string) error {
	if err := validateReplicaGTIDSet(subset); err != nil {
		return fmt.Errorf("target executed GTID set: %w", err)
	}
	if err := validateReplicaGTIDSet(superset); err != nil {
		return fmt.Errorf("candidate executed GTID set: %w", err)
	}
	// Both values come from server variables and have a strict GTID grammar;
	// quotes and other SQL tokens cannot occur. The workflow never supplies them.
	query := "SELECT GTID_SUBSET('" + subset + "', '" + superset + "')"
	out, err := runMysqlRead(ctx, ch, conn, query)
	if err != nil {
		return fmt.Errorf("check candidate GTID coverage: %w", err)
	}
	if out.ExitCode != 0 {
		return fmt.Errorf("candidate GTID coverage check failed: %s", strings.TrimSpace(out.Stderr))
	}
	if strings.TrimSpace(out.Stdout) != "1" {
		return fmt.Errorf("candidate new primary does not contain the target's retrieved source GTID set; refusing divergent or missing transactions")
	}
	return nil
}

func runReplicaMutation(ctx context.Context, ch channel.Channel, conn mysqlConn, sql, legacySQL string) error {
	out, err := runMysql(ctx, ch, conn, sql)
	if err != nil {
		return err
	}
	if out.ExitCode != 0 && legacySQL != "" && replicaSyntaxError(out.Stderr) {
		out, err = runMysql(ctx, ch, conn, legacySQL)
		if err != nil {
			return err
		}
	}
	if out.ExitCode != 0 {
		return fmt.Errorf("%s failed: %s", sql, strings.TrimSpace(out.Stderr))
	}
	return nil
}

func waitForReplicaDrain(ctx context.Context, ch channel.Channel, conn mysqlConn) (replicaStatus, error) {
	waitCtx, cancel := context.WithTimeout(ctx, replicaDrainTimeout)
	defer cancel()
	ticker := time.NewTicker(replicaPollInterval)
	defer ticker.Stop()
	for {
		out, err := runMysqlRead(waitCtx, ch, conn, replicaDrainedSQL)
		if err != nil {
			return replicaStatus{}, err
		}
		if out.ExitCode != 0 {
			return replicaStatus{}, fmt.Errorf("relay drain query failed: %s", strings.TrimSpace(out.Stderr))
		}
		if strings.TrimSpace(out.Stdout) == "1" {
			return readReplicaStatus(waitCtx, ch, conn)
		}
		select {
		case <-waitCtx.Done():
			return replicaStatus{}, fmt.Errorf("retrieved GTID set was not fully applied within %s", replicaDrainTimeout)
		case <-ticker.C:
		}
	}
}

func waitForReplicaHealthy(ctx context.Context, ch channel.Channel, conn mysqlConn, newPrimary string) error {
	waitCtx, cancel := context.WithTimeout(ctx, replicaStartTimeout)
	defer cancel()
	ticker := time.NewTicker(replicaPollInterval)
	defer ticker.Stop()
	for {
		status, err := readReplicaStatus(waitCtx, ch, conn)
		if err != nil {
			return err
		}
		if replicaHealthyAt(status, newPrimary) {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("replication did not become healthy on %s within %s (IO=%s SQL=%s Last_IO_Errno=%s Last_SQL_Errno=%s)",
				newPrimary, replicaStartTimeout, status.value("Slave_IO_Running"), status.value("Slave_SQL_Running"), status.value("Last_IO_Errno"), status.value("Last_SQL_Errno"))
		case <-ticker.C:
		}
	}
}

func replicaHealthyAt(status replicaStatus, newPrimary string) bool {
	return status.value("Master_Host") == newPrimary &&
		status.value("Auto_Position") == "1" &&
		status.value("Slave_IO_Running") == "Yes" &&
		status.value("Slave_SQL_Running") == "Yes" &&
		status.value("Last_IO_Errno") == "0" &&
		status.value("Last_SQL_Errno") == "0"
}

func replicaSwitchStoppedError(stage string, err error) error {
	return fmt.Errorf("mysql.replica_switch: %s: %w; inspect SHOW REPLICA STATUS (SHOW SLAVE STATUS on older servers) before retrying because replication may be stopped or repointed", stage, err)
}

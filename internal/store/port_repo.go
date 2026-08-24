package store

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/Dealisto/almanaut/internal/domain"
)

// PortRepo persists Port entities in SQLite.
type PortRepo struct{ db DBTX }

func NewPortRepo(db *sql.DB) *PortRepo          { return &PortRepo{db: db} }
func (r *PortRepo) WithTx(tx *sql.Tx) *PortRepo { return &PortRepo{db: tx} }
func (r *PortRepo) DeleteTx(tx *sql.Tx, id int64) error {
	return r.WithTx(tx).Delete(id)
}
func (r *PortRepo) CreateTx(tx *sql.Tx, v domain.Port) (int64, error) {
	return r.WithTx(tx).Create(v)
}
func (r *PortRepo) UpdateTx(tx *sql.Tx, v domain.Port) error {
	return r.WithTx(tx).Update(v)
}
func (r *PortRepo) GetTx(tx *sql.Tx, id int64) (domain.Port, error) {
	return r.WithTx(tx).Get(id)
}

func (r *PortRepo) Count() (int, error) {
	var n int
	if err := r.db.QueryRow(`SELECT COUNT(*) FROM ports`).Scan(&n); err != nil {
		return 0, fmt.Errorf("count ports: %w", err)
	}
	return n, nil
}

const portColumns = `id, owner_type, owner_id, nic_id, name, mac, mgmt_only, peer_port_id, notes`

// portNaturalOrder sorts ports by owner, then name length before name, so
// "Port 2" comes before "Port 10".
const portNaturalOrder = ` ORDER BY owner_type, owner_id, LENGTH(name), name`

// claimPeer keeps every port in at most one link when selfID connects to
// peerID: like re-patching a cable, the new link wins. It disconnects the
// previous claimant of the peer, the peer's own outgoing pointer, and (when
// selfID is known, i.e. on update) stale pointers at this port.
func (r *PortRepo) claimPeer(selfID, peerID int64) error {
	if peerID == 0 {
		return nil
	}
	if _, err := r.db.Exec(`UPDATE ports SET peer_port_id = 0 WHERE peer_port_id = ? AND id <> ?`, peerID, selfID); err != nil {
		return fmt.Errorf("release peer claims: %w", err)
	}
	if _, err := r.db.Exec(`UPDATE ports SET peer_port_id = 0 WHERE id = ?`, peerID); err != nil {
		return fmt.Errorf("release peer link: %w", err)
	}
	if selfID != 0 {
		if _, err := r.db.Exec(`UPDATE ports SET peer_port_id = 0 WHERE peer_port_id = ?`, selfID); err != nil {
			return fmt.Errorf("release stale claims: %w", err)
		}
	}
	return nil
}

func (r *PortRepo) Create(v domain.Port) (int64, error) {
	if err := r.claimPeer(0, v.PeerPortID); err != nil {
		return 0, err
	}
	res, err := r.db.Exec(
		`INSERT INTO ports (owner_type, owner_id, nic_id, name, mac, mgmt_only, peer_port_id, notes) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		v.OwnerType, v.OwnerID, v.NICID, v.Name, v.MAC, v.MgmtOnly, v.PeerPortID, v.Notes,
	)
	if err != nil {
		return 0, fmt.Errorf("insert port: %w", err)
	}
	return res.LastInsertId()
}

// Get resolves the derived fields with targeted lookups instead of scanning
// every port the way List's decorate does.
func (r *PortRepo) Get(id int64) (domain.Port, error) {
	row := r.db.QueryRow(`SELECT `+portColumns+` FROM ports WHERE id = ?`, id)
	v, err := scanPort(row)
	if err != nil {
		return domain.Port{}, err
	}
	v.OwnerName, err = r.ownerName(v.OwnerType, v.OwnerID)
	if err != nil {
		return domain.Port{}, err
	}
	if v.NICID != 0 {
		var name string
		switch err := r.db.QueryRow(`SELECT name FROM nics WHERE id = ?`, v.NICID).Scan(&name); {
		case errors.Is(err, sql.ErrNoRows):
			name = deletedRef("nic", v.NICID)
		case err != nil:
			return domain.Port{}, fmt.Errorf("query nic name: %w", err)
		}
		v.NICName = name
	}
	peerID := v.PeerPortID
	if peerID == 0 {
		switch err := r.db.QueryRow(`SELECT id FROM ports WHERE peer_port_id = ?`+portNaturalOrder+` LIMIT 1`, id).Scan(&peerID); {
		case errors.Is(err, sql.ErrNoRows):
			peerID = 0
		case err != nil:
			return domain.Port{}, fmt.Errorf("query reverse peer: %w", err)
		}
	}
	if peerID != 0 {
		v.PeerID = peerID
		var peerType, peerName string
		var peerOwner int64
		switch err := r.db.QueryRow(`SELECT owner_type, owner_id, name FROM ports WHERE id = ?`, peerID).Scan(&peerType, &peerOwner, &peerName); {
		case errors.Is(err, sql.ErrNoRows):
			v.PeerLabel = deletedRef("port", peerID)
		case err != nil:
			return domain.Port{}, fmt.Errorf("query peer: %w", err)
		default:
			owner, err := r.ownerName(peerType, peerOwner)
			if err != nil {
				return domain.Port{}, err
			}
			v.PeerLabel = owner + " / " + peerName
		}
	}
	return v, nil
}

// ownerName resolves a port owner reference to its display name with a single
// row lookup, marking a dangling reference as deleted.
func (r *PortRepo) ownerName(ownerType string, ownerID int64) (string, error) {
	table := "hosts"
	if ownerType == "hardware" {
		table = "hardware"
	}
	var name string
	switch err := r.db.QueryRow(`SELECT name FROM `+table+` WHERE id = ?`, ownerID).Scan(&name); {
	case errors.Is(err, sql.ErrNoRows):
		return deletedRef(ownerType, ownerID), nil
	case err != nil:
		return "", fmt.Errorf("query %s name: %w", table, err)
	}
	return name, nil
}

// deletedRef marks a dangling soft reference in a display name.
func deletedRef(typ string, id int64) string {
	return fmt.Sprintf("%s:%d (deleted)", typ, id)
}

// List returns all ports grouped by owner, with names in natural order
// (length before lexicographic, so "Port 2" sorts before "Port 10").
func (r *PortRepo) List() ([]domain.Port, error) {
	items, err := r.listRaw()
	if err != nil {
		return nil, err
	}
	return r.decorate(items)
}

func (r *PortRepo) listRaw() ([]domain.Port, error) {
	rows, err := r.db.Query(`SELECT ` + portColumns + ` FROM ports` + portNaturalOrder)
	if err != nil {
		return nil, fmt.Errorf("query ports: %w", err)
	}
	defer rows.Close()
	items := []domain.Port{}
	for rows.Next() {
		v, err := scanPort(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, v)
	}
	return items, rows.Err()
}

func (r *PortRepo) Update(v domain.Port) error {
	if err := r.claimPeer(v.ID, v.PeerPortID); err != nil {
		return err
	}
	res, err := r.db.Exec(
		`UPDATE ports SET owner_type=?, owner_id=?, nic_id=?, name=?, mac=?, mgmt_only=?, peer_port_id=?, notes=? WHERE id=?`,
		v.OwnerType, v.OwnerID, v.NICID, v.Name, v.MAC, v.MgmtOnly, v.PeerPortID, v.Notes, v.ID,
	)
	if err != nil {
		return fmt.Errorf("update port: %w", err)
	}
	return rowsAffectedOrNotFound(res)
}

// Delete removes the port and clears any peer pointer on other ports that
// referenced it, so no dangling links survive.
func (r *PortRepo) Delete(id int64) error {
	if _, err := r.db.Exec(`UPDATE ports SET peer_port_id = 0 WHERE peer_port_id = ?`, id); err != nil {
		return fmt.Errorf("clear peer refs: %w", err)
	}
	if _, err := r.db.Exec(`DELETE FROM ports WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete port: %w", err)
	}
	return nil
}

// decorate fills the derived fields on each port: the owner and NIC display
// names, and the effective peer. The peer link is stored on one side only, so
// each port first uses its own pointer and otherwise the first port pointing
// back at it; the label is "<peer owner> / <peer name>". items must be the
// full port universe (List's result is) — the reverse-peer index is built
// from it.
func (r *PortRepo) decorate(items []domain.Port) ([]domain.Port, error) {
	if len(items) == 0 {
		return items, nil
	}
	hosts, err := entityNames(r.db, "hosts")
	if err != nil {
		return nil, err
	}
	hardware, err := entityNames(r.db, "hardware")
	if err != nil {
		return nil, err
	}
	nics, err := entityNames(r.db, "nics")
	if err != nil {
		return nil, err
	}
	ownerName := func(ownerType string, ownerID int64) string {
		names := hosts
		if ownerType == "hardware" {
			names = hardware
		}
		if name, ok := names[ownerID]; ok {
			return name
		}
		return deletedRef(ownerType, ownerID)
	}

	byID := map[int64]domain.Port{}
	reverse := map[int64]int64{} // pointed-at port id → first port pointing at it
	for _, p := range items {
		byID[p.ID] = p
		if p.PeerPortID != 0 {
			if _, ok := reverse[p.PeerPortID]; !ok {
				reverse[p.PeerPortID] = p.ID
			}
		}
	}

	for i := range items {
		p := &items[i]
		p.OwnerName = ownerName(p.OwnerType, p.OwnerID)
		if p.NICID != 0 {
			name, ok := nics[p.NICID]
			if !ok {
				name = deletedRef("nic", p.NICID)
			}
			p.NICName = name
		}
		peerID := p.PeerPortID
		if peerID == 0 {
			peerID = reverse[p.ID]
		}
		if peerID != 0 {
			p.PeerID = peerID
			if peer, ok := byID[peerID]; ok {
				p.PeerLabel = ownerName(peer.OwnerType, peer.OwnerID) + " / " + peer.Name
			} else {
				p.PeerLabel = deletedRef("port", peerID)
			}
		}
	}
	return items, nil
}

func scanPort(s scanner) (domain.Port, error) {
	var v domain.Port
	if err := s.Scan(&v.ID, &v.OwnerType, &v.OwnerID, &v.NICID, &v.Name, &v.MAC, &v.MgmtOnly, &v.PeerPortID, &v.Notes); err != nil {
		return domain.Port{}, notFound(fmt.Errorf("scan port: %w", err))
	}
	return v, nil
}

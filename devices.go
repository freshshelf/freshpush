package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/big"
	"time"
)

var (
	wrongCode    = &problem{400, "确认码错误或已失效"}
	changedToken = &problem{409, "令牌已变更，请重新授权"}
)

func (a *action) bind() (any, error) {
	var in struct {
		ID, Token      string
		ConsentVersion int
	}
	if err := decode(a.body, &in); err != nil || !deviceFormat.MatchString(in.ID) || len(in.Token) > 4096 || !tokenFormat.MatchString(in.Token) || in.ConsentVersion != 1 {
		return nil, bad("需要设备引用、令牌及持有人同意")
	}
	if !a.approved {
		return nil, forbidden
	}
	fp := a.hash("fingerprint", in.Token)
	now := a.now.Unix()
	// Count only live devices; a resend replaces a pending challenge.
	var count int
	if err := a.tx.QueryRow("SELECT count(*) FROM devices WHERE family=? AND (verified>0 OR (expires>? AND id<>?))", a.family, now, in.ID).Scan(&count); err != nil {
		return nil, err
	}
	if count >= a.quota {
		return nil, limited
	}
	for _, rule := range []struct {
		bucket       string
		seconds, max int
	}{
		{"target-minute:" + fp, 60, 1}, {"target-day:" + fp, 86400, 3},
		{"bind-family:" + a.family, 3600, 30}, {"bind-ip:" + a.source, 3600, 60}, {"all", 60, 120},
	} {
		if err := a.limit(rule.bucket, rule.seconds, rule.max); err != nil {
			return nil, err
		}
	}
	challenge := randomID(16)
	codeNum, err := rand.Int(rand.Reader, big.NewInt(1000000))
	if err != nil {
		return nil, err
	}
	code := fmt.Sprintf("%06d", codeNum)
	versionNum, err := rand.Int(rand.Reader, big.NewInt(1<<48))
	if err != nil {
		return nil, err
	}
	version := versionNum.Int64() + 1
	until := a.now.Add(5 * time.Minute)
	encrypted := a.seal(in.Token, bindingKey(a.family, in.ID, version))
	proof := a.hash("verify:"+challenge, code)
	// Reissuing for the same pending token invalidates the old code even
	// if a failed NAS registration lost the original response and id.
	if _, err = a.tx.Exec("DELETE FROM devices WHERE family=? AND verified=0 AND (id=? OR fingerprint=?)", a.family, in.ID, fp); err != nil {
		return nil, err
	}
	res, err := a.tx.Exec(`INSERT INTO devices(family,id,version,fingerprint,ciphertext,consent,created,challenge,proof,expires)
 VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(family,id) DO NOTHING`, a.family, in.ID, version, fp, encrypted, in.ConsentVersion, now, challenge, proof, until.Unix())
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, conflict
	}
	a.after = func() error {
		var active int
		if err := a.db.QueryRow(`SELECT count(*) FROM devices d JOIN families f ON d.family=f.id WHERE f.enabled=1 AND d.challenge=? AND d.expires>?`, challenge, a.service.now().Unix()).Scan(&active); err != nil {
			return err
		}
		if active != 1 {
			return conflict
		}
		text := fmt.Sprintf("家庭 %s 申请绑定，确认码 %s，5 分钟有效。请核对家庭，非本人操作请忽略。", a.family, code)
		state := a.verification.Send(context.Background(), in.Token, huaweiVerifyTitle, text, false)
		if state == "accepted" {
			return nil
		}
		return a.challengeFailure(state, challenge, in.ID)
	}
	return object{"verificationId": challenge, "expiresAt": until.UTC(), "version": version}, nil
}

// A timeout can still result in a delivered code. Leave the challenge usable
// in that case, but explicitly retire it on a definitive provider rejection.
func (a *action) challengeFailure(state, challenge, id string) error {
	tx, err := a.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT INTO audit VALUES(?,?,?,?)", a.now.Unix(), "verify_"+state, a.family, id); err != nil {
		return err
	}
	if state == "unknown" {
		return tx.Commit()
	}
	failure := &problem{422, "华为未受理确认码，请联系维护者核对配置"}
	result, err := json.Marshal(object{"error": failure.message})
	if err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM devices WHERE family=? AND challenge=?", a.family, challenge); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE operations SET code=?, result=? WHERE family=? AND key=?", failure.code, result, a.family, a.key); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return failure
}

func (a *action) verify() (any, error) {
	var in struct {
		VerificationID, Code string
		ConfirmTransfer      bool
	}
	if err := decode(a.body, &in); err != nil || !deviceFormat.MatchString(in.VerificationID) || !digits.MatchString(in.Code) || !in.ConfirmTransfer {
		return nil, bad("请确认设备归属并输入 6 位确认码")
	}
	if !a.approved {
		return nil, forbidden
	}
	var fp, proof string
	var t target
	now := a.now.Unix()
	err := a.tx.QueryRow(`SELECT id,version,fingerprint,proof FROM devices WHERE family=? AND challenge=? AND verified=0 AND expires>? AND attempts<5`, a.family, in.VerificationID, now).Scan(&t.ID, &t.Version, &fp, &proof)
	if err == sql.ErrNoRows {
		return nil, notFound
	}
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(a.hash("verify:"+in.VerificationID, in.Code)), []byte(proof)) != 1 {
		if _, err = a.tx.Exec("UPDATE devices SET attempts=attempts+1 WHERE challenge=?", in.VerificationID); err != nil {
			return nil, err
		}
		if _, err = a.tx.Exec("DELETE FROM devices WHERE challenge=? AND attempts>=5", in.VerificationID); err != nil {
			return nil, err
		}
		return nil, wrongCode
	}
	var count int
	if err = a.tx.QueryRow("SELECT count(*) FROM devices WHERE family=? AND verified>0 AND fingerprint<>?", a.family, fp).Scan(&count); err != nil {
		return nil, err
	}
	if count >= a.quota {
		return nil, limited
	}
	// The ownership transfer and the invalidation of all other challenges
	// for this token are atomic. Delivery rechecks both version and owner.
	if _, err = a.tx.Exec("DELETE FROM devices WHERE fingerprint=? AND (family<>? OR id<>?)", fp, a.family, t.ID); err != nil {
		return nil, err
	}
	_, err = a.tx.Exec("UPDATE devices SET verified=?,challenge=NULL,proof=NULL,expires=NULL WHERE family=? AND id=?", now, a.family, t.ID)
	return t, err
}
func (a *action) refresh() (any, error) {
	var in struct {
		target
		Token string
	}
	if err := decode(a.body, &in); err != nil || len(in.Token) > 4096 || !tokenFormat.MatchString(in.Token) {
		return nil, bad("请检查设备信息")
	}
	var fp string
	err := a.tx.QueryRow("SELECT fingerprint FROM devices WHERE family=? AND id=? AND version=? AND verified>0", a.family, in.ID, in.Version).Scan(&fp)
	if err == sql.ErrNoRows {
		return nil, notFound
	}
	if err != nil {
		return nil, err
	}
	if fp != a.hash("fingerprint", in.Token) {
		if _, err = a.tx.Exec("DELETE FROM devices WHERE family=? AND id=? AND version=?", a.family, in.ID, in.Version); err != nil {
			return nil, err
		}
		return nil, changedToken
	}
	return in.target, nil
}
func (a *action) remove(id string) (any, error) {
	var in struct{ Version int64 }
	if err := decode(a.body, &in); err != nil || in.Version < 1 || !deviceFormat.MatchString(id) {
		return nil, bad("请检查设备版本")
	}
	_, err := a.tx.Exec("DELETE FROM devices WHERE family=? AND id=? AND version=?", a.family, id, in.Version)
	return object{"ok": true}, err
}

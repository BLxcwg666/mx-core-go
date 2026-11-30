package models

import (
	"encoding/json"
	"time"
)

// These models are also serialized as-is (nested in posts and search results, aggregate, admin lists),
// not only through DTO builders. They apply the same rule as the DTOs: `modified` is null for a row
// that was never edited, instead of echoing created_at (or 0001-01-01 for a NULL updated_at).
// The local `plain` type drops the method, so json.Marshal does not recurse.

type nullableModified struct {
	Modified *time.Time `json:"modified"`
}

func (m CategoryModel) MarshalJSON() ([]byte, error) {
	type plain CategoryModel
	return json.Marshal(struct {
		plain
		nullableModified
	}{plain(m), nullableModified{NullableModified(m.CreatedAt, m.UpdatedAt)}})
}

func (m TopicModel) MarshalJSON() ([]byte, error) {
	type plain TopicModel
	return json.Marshal(struct {
		plain
		nullableModified
	}{plain(m), nullableModified{NullableModified(m.CreatedAt, m.UpdatedAt)}})
}

func (m SayModel) MarshalJSON() ([]byte, error) {
	type plain SayModel
	return json.Marshal(struct {
		plain
		nullableModified
	}{plain(m), nullableModified{NullableModified(m.CreatedAt, m.UpdatedAt)}})
}

func (m ReaderModel) MarshalJSON() ([]byte, error) {
	type plain ReaderModel
	return json.Marshal(struct {
		plain
		nullableModified
	}{plain(m), nullableModified{NullableModified(m.CreatedAt, m.UpdatedAt)}})
}

func (m SubscribeModel) MarshalJSON() ([]byte, error) {
	type plain SubscribeModel
	return json.Marshal(struct {
		plain
		nullableModified
	}{plain(m), nullableModified{NullableModified(m.CreatedAt, m.UpdatedAt)}})
}

func (m AISummaryModel) MarshalJSON() ([]byte, error) {
	type plain AISummaryModel
	return json.Marshal(struct {
		plain
		nullableModified
	}{plain(m), nullableModified{NullableModified(m.CreatedAt, m.UpdatedAt)}})
}

func (m AIDeepReadingModel) MarshalJSON() ([]byte, error) {
	type plain AIDeepReadingModel
	return json.Marshal(struct {
		plain
		nullableModified
	}{plain(m), nullableModified{NullableModified(m.CreatedAt, m.UpdatedAt)}})
}

func (m MetaPresetModel) MarshalJSON() ([]byte, error) {
	type plain MetaPresetModel
	return json.Marshal(struct {
		plain
		nullableModified
	}{plain(m), nullableModified{NullableModified(m.CreatedAt, m.UpdatedAt)}})
}

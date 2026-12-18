package hardcover

import (
	"context"
	"fmt"
)

// PrivacyPrivate is Hardcover's privacy setting for something only its owner
// sees. A list's separate public field reads true even then (seen 2026-12-17),
// so the setting is what counts.
const PrivacyPrivate = 3

// CreatePrivateList makes a list only the account can see and returns its id.
// It needs a key with the write:lists scope.
func (c *Client) CreatePrivateList(ctx context.Context, name, description string) (int, error) {
	var out struct {
		Result *struct {
			ID     *int    `json:"id"`
			Errors *string `json:"errors"`
		} `json:"result"`
	}
	err := c.query(ctx, `mutation($o: ListInput!) { result: insert_list(object: $o) { id errors } }`,
		map[string]any{"o": map[string]any{"name": name, "description": description, "privacy_setting_id": PrivacyPrivate}}, &out)
	if err != nil {
		return 0, err
	}
	if out.Result == nil || out.Result.ID == nil {
		msg := "no id"
		if out.Result != nil && out.Result.Errors != nil {
			msg = *out.Result.Errors
		}
		return 0, fmt.Errorf("hardcover: creating list: %s", msg)
	}
	return *out.Result.ID, nil
}

// MakeListPrivate sets a list back to private.
func (c *Client) MakeListPrivate(ctx context.Context, listID int) error {
	var out struct {
		Result *struct {
			ID     *int    `json:"id"`
			Errors *string `json:"errors"`
		} `json:"result"`
	}
	err := c.query(ctx, `mutation($id: Int!, $o: ListInput!) { result: update_list(id: $id, object: $o) { id errors } }`,
		map[string]any{"id": listID, "o": map[string]any{"privacy_setting_id": PrivacyPrivate}}, &out)
	if err != nil {
		return err
	}
	if out.Result == nil || out.Result.ID == nil || (out.Result.Errors != nil && *out.Result.Errors != "") {
		return fmt.Errorf("hardcover: making list %d private failed", listID)
	}
	return nil
}

// AddToList puts a book on a list.
func (c *Client) AddToList(ctx context.Context, listID, bookID int) error {
	var out struct {
		Result *struct {
			ID *int `json:"id"`
		} `json:"result"`
	}
	err := c.query(ctx, `mutation($o: ListBookInput!) { result: insert_list_book(object: $o) { id } }`,
		map[string]any{"o": map[string]any{"list_id": listID, "book_id": bookID}}, &out)
	if err != nil {
		return err
	}
	if out.Result == nil || out.Result.ID == nil {
		return fmt.Errorf("hardcover: adding book %d to list %d failed", bookID, listID)
	}
	return nil
}

// RemoveFromList takes an entry off a list, by its list_book id.
func (c *Client) RemoveFromList(ctx context.Context, entryID int) error {
	var out struct {
		Result *struct {
			ID *int `json:"id"`
		} `json:"result"`
	}
	err := c.query(ctx, `mutation($id: Int!) { result: delete_list_book(id: $id) { id } }`, map[string]any{"id": entryID}, &out)
	if err != nil {
		return err
	}
	if out.Result == nil || out.Result.ID == nil {
		return fmt.Errorf("hardcover: removing list entry %d failed", entryID)
	}
	return nil
}

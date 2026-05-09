package domain

import "time"

type ArticleID int64

type Article struct {
	id          ArticleID
	url         CanonicalURL
	title       string
	body        string
	fetchedAt   time.Time
	publishedAt time.Time

	readAt *time.Time
}

func NewArticle() (*Article, error) {
	return nil, nil
}

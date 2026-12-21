package prplanner

import "time"

const queryRepoPRs = `
query ($owner: String!,$repoName: String! ) {
  repository(owner: $owner, name: $repoName) {
    pullRequests(states: OPEN, last: 20) {
      nodes { ` + prFieldQuery + `}}}}`

const queryRepoPR = `
query ($owner: String!,$repoName: String!, $prNumber: Int! ) {
  repository(owner: $owner, name: $repoName ) {
    pullRequest(number: $prNumber) {
     ` + prFieldQuery + `}}}`

const prFieldQuery = `
baseRefName
isCrossRepository
baseRepository {
  name
  owner {
    login
  }
  url
}
number
updatedAt
headRefName
headRefOid
isDraft
closed
merged
mergeCommit {
  oid
}
author {
  login
}
comments(last:100) {
  nodes {
    databaseId
    body
	updatedAt
    author {
      login
    }
  }
}
`

type gitPRRequest struct {
	Query     string `json:"query,omitempty"`
	Variables struct {
		Owner    string `json:"owner"`
		RepoName string `json:"repoName"`
		PRNumber int    `json:"prNumber"`
	} `json:"variables"`
}

type Error struct {
	Message   string   `json:"message"`
	Path      []string `json:"path"`
	Locations []struct {
		Line   int `json:"line"`
		Column int `json:"column"`
	} `json:"locations"`
}

type gitPRsResponse struct {
	Data struct {
		Repository struct {
			PullRequests struct {
				Nodes []*pr `json:"nodes"`
			} `json:"pullRequests"`
		} `json:"repository"`
	} `json:"data"`
	Errors []Error `json:"errors"`
}

type gitPRResponse struct {
	Data struct {
		Repository struct {
			PullRequest *pr `json:"pullRequest"`
		} `json:"repository"`
	} `json:"data"`
	Errors []Error `json:"errors"`
}

type pr struct {
	Number            int       `json:"number"`
	BaseRefName       string    `json:"baseRefName"`
	IsCrossRepository bool      `json:"isCrossRepository"`
	BaseRepository    prRepo    `json:"baseRepository"`
	HeadRefName       string    `json:"headRefName"`
	HeadRefOid        string    `json:"headRefOid"`
	IsDraft           bool      `json:"isDraft"`
	Closed            bool      `json:"closed"`
	Merged            bool      `json:"merged"`
	MergeCommit       Commit    `json:"mergeCommit"`
	UpdatedAt         time.Time `json:"updatedAt"`
	Author            author    `json:"author"`
	Comments          struct {
		Nodes []prComment `json:"nodes"`
	} `json:"comments"`
}

type author struct {
	Login string `json:"login"`
}

type prRepo struct {
	Name  string `json:"name"`
	URL   string `json:"url"`
	Owner struct {
		Login string `json:"login"`
	} `json:"owner"`
}

type Commit struct {
	Oid string `json:"oid"`
}

type prComment struct {
	DatabaseID int       `json:"databaseId"`
	Author     author    `json:"author"`
	Body       string    `json:"body"`
	UpdatedAt  time.Time `json:"updatedAt"`
}

type GitHubWebhook struct {
	Action     string
	Number     int
	Repository struct {
		Name  string
		Owner struct {
			Login string
		}
		URL string
	}
	PullRequest struct {
		Draft          bool
		Merged         bool
		MergeCommitSHA string
	}
}

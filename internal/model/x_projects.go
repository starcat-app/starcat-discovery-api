// X 项目目录只承载公开仓库事实与最小原帖证据。
package model

import "time"

// XProjectAccount 使用稳定的字符串用户 ID，handle 可以在下次发布时更新。
type XProjectAccount struct {
	ID     string `json:"id"`
	Handle string `json:"handle"`
}

// XProjectEvidenceIndex 是客户端在读取原帖清单前用于筛选和排序的投影。
type XProjectEvidenceIndex struct {
	RepoID      int64     `json:"repo_id"`
	PostID      string    `json:"post_id"`
	AuthorID    string    `json:"author_id"`
	PublishedAt time.Time `json:"published_at"`
}

// XProjectSource 保存原帖回链和核验时刻，正文与 URL 实体仅在本轮处理时存在。
type XProjectSource struct {
	XProjectEvidenceIndex
	AuthorHandle string    `json:"author_handle"`
	URL          string    `json:"url"`
	LinkKind     string    `json:"link_kind"`
	VerifiedAt   time.Time `json:"verified_at"`
}

// XProjectVersion 将目录和原帖清单绑定到同一次原子发布。
type XProjectVersion struct {
	Revision    int64     `json:"revision"`
	GeneratedAt time.Time `json:"generated_at"`
	Complete    bool      `json:"complete"`
}

// XProjectCatalog 是客户端一次导入并在本地分页的完整目录。
type XProjectCatalog struct {
	XProjectVersion
	Total         int                     `json:"total"`
	Accounts      []XProjectAccount       `json:"accounts"`
	Repositories  []DiscoveryItem         `json:"repositories"`
	EvidenceIndex []XProjectEvidenceIndex `json:"evidence_index"`
}

// XProjectSources 随仓库详情按需读取，独立于该仓库在中栏匹配的筛选条件。
type XProjectSources struct {
	XProjectVersion
	RepoID  int64            `json:"repo_id"`
	Sources []XProjectSource `json:"sources"`
}

const XProjectMaxBodyBytes = 16 << 20
